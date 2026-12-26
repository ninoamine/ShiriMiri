// Package store persists contexts, users, sessions and settings in PostgreSQL.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
)

// Context is a logical isolation boundary (development, quality, production...).
type Context struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Color       string            `json:"color"`
	Labels      map[string]string `json:"labels"`
	CreatedAt   time.Time         `json:"createdAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
}

// Paas is one platform service that belongs to a context (a Kubernetes
// cluster today). Config holds non-secret settings; Secret is the encrypted
// credential blob.
type Paas struct {
	ID        int64
	Context   string
	Name      string
	Type      string // "kubernetes"
	Config    map[string]string
	Secret    []byte
	Status    string // connected | unreachable
	Message   string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Environment is a named entry inside a context (staging, production...).
type Environment struct {
	Context     string    `json:"context"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"createdAt"`
}

type User struct {
	ID   int64
	Name string
	Hash string
}

// Store is what the rest of the program needs from the database.
type Store interface {
	ListContexts(ctx context.Context) ([]Context, error)
	GetContext(ctx context.Context, name string) (*Context, error)
	CreateContext(ctx context.Context, c Context) error
	UpdateContext(ctx context.Context, c Context) error
	DeleteContext(ctx context.Context, name string) error

	ListPaas(ctx context.Context, contextName string) ([]Paas, error)
	GetPaas(ctx context.Context, contextName, typ, name string) (*Paas, error)
	CreatePaas(ctx context.Context, p Paas) error
	UpdatePaas(ctx context.Context, p Paas) error // by context+type+name; keeps ID and CreatedAt
	DeletePaas(ctx context.Context, contextName, typ, name string) error
	// InterruptedPaas marks every "installing" row failed (the server restarted mid-install).
	InterruptedPaas(ctx context.Context) error

	ListEnvironments(ctx context.Context, contextName string) ([]Environment, error)
	CreateEnvironment(ctx context.Context, e Environment) error
	DeleteEnvironment(ctx context.Context, contextName, name string) error

	// CreateFirstUser inserts a user only while the users table is empty.
	CreateFirstUser(ctx context.Context, name, hash string) error
	CountUsers(ctx context.Context) (int, error)
	UserByName(ctx context.Context, name string) (*User, error)
	CreateSession(ctx context.Context, tokenHash []byte, userID int64, expires time.Time) error
	SessionUser(ctx context.Context, tokenHash []byte) (*User, error)
	DeleteSession(ctx context.Context, tokenHash []byte) error

	GetSetting(ctx context.Context, key string) (string, bool, error)
	SetSetting(ctx context.Context, key, value string) error
	Ping(ctx context.Context) error
}

//go:embed migrations/*.sql
var migrationFS embed.FS

type PG struct{ pool *pgxpool.Pool }

// Open connects (retrying for up to 30s, so compose start order does not
// matter), then applies pending migrations.
func Open(ctx context.Context, url string) (*PG, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err = pool.Ping(ctx); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("reach postgres: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	p := &PG{pool: pool}
	return p, p.migrate(ctx)
}

func (p *PG) Close() { p.pool.Close() }

func (p *PG) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }

func (p *PG) migrate(ctx context.Context) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialise concurrent starters.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7355608)`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY)`); err != nil {
		return err
	}
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, n := range names {
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name=$1)`, n).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sql, _ := migrationFS.ReadFile("migrations/" + n)
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			return fmt.Errorf("migration %s: %w", n, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, n); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

const ctxCols = `name, description, color, labels, created_at, updated_at`

func scanContext(r pgx.Row) (*Context, error) {
	var c Context
	if err := r.Scan(&c.Name, &c.Description, &c.Color, &c.Labels, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	if c.Labels == nil {
		c.Labels = map[string]string{}
	}
	return &c, nil
}

func (p *PG) ListContexts(ctx context.Context) ([]Context, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+ctxCols+` FROM contexts ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Context{}
	for rows.Next() {
		c, err := scanContext(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (p *PG) GetContext(ctx context.Context, name string) (*Context, error) {
	c, err := scanContext(p.pool.QueryRow(ctx, `SELECT `+ctxCols+` FROM contexts WHERE lower(name)=lower($1)`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

func (p *PG) CreateContext(ctx context.Context, c Context) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO contexts (name, description, color, labels) VALUES ($1,$2,$3,$4)`,
		c.Name, c.Description, c.Color, c.Labels)
	if isUnique(err) {
		return ErrExists
	}
	return err
}

func (p *PG) UpdateContext(ctx context.Context, c Context) error {
	t, err := p.pool.Exec(ctx, `UPDATE contexts SET description=$2, color=$3, labels=$4, updated_at=now() WHERE lower(name)=lower($1)`,
		c.Name, c.Description, c.Color, c.Labels)
	if err == nil && t.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (p *PG) DeleteContext(ctx context.Context, name string) error {
	t, err := p.pool.Exec(ctx, `DELETE FROM contexts WHERE lower(name)=lower($1)`, name)
	if err == nil && t.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (p *PG) CreateFirstUser(ctx context.Context, name, hash string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE users IN EXCLUSIVE MODE`); err != nil {
		return err
	}
	t, err := tx.Exec(ctx, `INSERT INTO users (name, hash) SELECT $1, $2 WHERE NOT EXISTS (SELECT 1 FROM users)`, name, hash)
	if err != nil {
		return err
	}
	if t.RowsAffected() == 0 {
		return ErrExists
	}
	return tx.Commit(ctx)
}

func (p *PG) CountUsers(ctx context.Context) (n int, err error) {
	err = p.pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return
}

func (p *PG) UserByName(ctx context.Context, name string) (*User, error) {
	var u User
	err := p.pool.QueryRow(ctx, `SELECT id, name, hash FROM users WHERE lower(name)=lower($1)`, name).Scan(&u.ID, &u.Name, &u.Hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

func (p *PG) CreateSession(ctx context.Context, h []byte, uid int64, exp time.Time) error {
	_, _ = p.pool.Exec(ctx, `DELETE FROM sessions WHERE expires_at < now()`)
	_, err := p.pool.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ($1,$2,$3)`, h, uid, exp)
	return err
}

func (p *PG) SessionUser(ctx context.Context, h []byte) (*User, error) {
	var u User
	err := p.pool.QueryRow(ctx, `SELECT u.id, u.name, u.hash FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.token_hash=$1 AND s.expires_at > now()`, h).Scan(&u.ID, &u.Name, &u.Hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

func (p *PG) DeleteSession(ctx context.Context, h []byte) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash=$1`, h)
	return err
}

func (p *PG) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := p.pool.QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (p *PG) SetSetting(ctx context.Context, key, value string) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1,$2) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, key, value)
	return err
}

const paasCols = `id, context, name, type, config, secret, status, message, created_at, updated_at`

func scanPaas(r pgx.Row) (*Paas, error) {
	var p Paas
	if err := r.Scan(&p.ID, &p.Context, &p.Name, &p.Type, &p.Config, &p.Secret, &p.Status, &p.Message,
		&p.CreatedAt, &p.UpdatedAt); err != nil {
		return nil, err
	}
	if p.Config == nil {
		p.Config = map[string]string{}
	}
	return &p, nil
}

func (p *PG) ListPaas(ctx context.Context, contextName string) ([]Paas, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+paasCols+` FROM paas WHERE lower(context)=lower($1) ORDER BY lower(name)`, contextName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Paas{}
	for rows.Next() {
		x, err := scanPaas(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *x)
	}
	return out, rows.Err()
}

func (p *PG) GetPaas(ctx context.Context, contextName, typ, name string) (*Paas, error) {
	x, err := scanPaas(p.pool.QueryRow(ctx, `SELECT `+paasCols+` FROM paas WHERE lower(context)=lower($1) AND type=$3 AND lower(name)=lower($2)`, contextName, name, typ))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return x, err
}

func (p *PG) CreatePaas(ctx context.Context, x Paas) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO paas (context, name, type, config, secret, status, message)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		x.Context, x.Name, x.Type, x.Config, x.Secret, x.Status, x.Message)
	if isUnique(err) {
		return ErrExists
	}
	return err
}

func (p *PG) UpdatePaas(ctx context.Context, x Paas) error {
	t, err := p.pool.Exec(ctx, `UPDATE paas SET config=$3, secret=$4, status=$5, message=$6, updated_at=now()
		WHERE lower(context)=lower($1) AND lower(name)=lower($2) AND type=$7`,
		x.Context, x.Name, x.Config, x.Secret, x.Status, x.Message, x.Type)
	if err == nil && t.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (p *PG) DeletePaas(ctx context.Context, contextName, typ, name string) error {
	t, err := p.pool.Exec(ctx, `DELETE FROM paas WHERE lower(context)=lower($1) AND type=$3 AND lower(name)=lower($2)`, contextName, name, typ)
	if err == nil && t.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (p *PG) InterruptedPaas(ctx context.Context) error {
	_, err := p.pool.Exec(ctx, `UPDATE paas SET status='failed', message='interrupted by a server restart; delete it and add it again', updated_at=now() WHERE status='installing'`)
	return err
}

func (p *PG) ListEnvironments(ctx context.Context, contextName string) ([]Environment, error) {
	rows, err := p.pool.Query(ctx, `SELECT context, name, description, created_at FROM environments WHERE lower(context)=lower($1) ORDER BY lower(name)`, contextName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Environment{}
	for rows.Next() {
		var e Environment
		if err := rows.Scan(&e.Context, &e.Name, &e.Description, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (p *PG) CreateEnvironment(ctx context.Context, e Environment) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO environments (context, name, description) VALUES ($1,$2,$3)`, e.Context, e.Name, e.Description)
	if isUnique(err) {
		return ErrExists
	}
	return err
}

func (p *PG) DeleteEnvironment(ctx context.Context, contextName, name string) error {
	t, err := p.pool.Exec(ctx, `DELETE FROM environments WHERE lower(context)=lower($1) AND lower(name)=lower($2)`, contextName, name)
	if err == nil && t.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
