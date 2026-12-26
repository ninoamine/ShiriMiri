// Package contexts manages contexts: validation, persistence in PostgreSQL and
// a read-through Valkey cache that never blocks work when Valkey is down.
package contexts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ninoamine/shirimiri/internal/kv"
	"github.com/ninoamine/shirimiri/internal/store"
)

// Prefix is the Valkey key prefix for everything the service caches.
const Prefix = "shirimiri:ctx:"

const (
	DefaultName    = "default"
	SettingTTL     = "cache_ttl_seconds"
	DefaultTTL     = 5 * time.Minute
	MinTTL         = 5 * time.Second
	MaxTTL         = 30 * 24 * time.Hour
	DefaultColor   = "#8b5cf6"
	maxDescription = 500
	maxLabels      = 20
)

var (
	nameRe  = regexp.MustCompile(`^[A-Za-z0-9-]{1,63}$`)
	colorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	keyRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,62}$`)

	ErrInvalid = errors.New("invalid")
)

// Service is safe for concurrent use.
type Service struct {
	Store store.Store
	Cache kv.Cache // may be nil
	Logf  func(string, ...any)

	ttl atomic.Int64 // nanoseconds
}

func New(s store.Store, c kv.Cache) *Service {
	sv := &Service{Store: s, Cache: c}
	sv.ttl.Store(int64(DefaultTTL))
	return sv
}

// LoadSettings reads the persisted cache TTL, if any. envTTL is used when
// nothing is persisted (0 keeps the built-in default).
func (s *Service) LoadSettings(ctx context.Context, envTTL time.Duration) error {
	if envTTL > 0 {
		s.ttl.Store(int64(envTTL))
	}
	v, ok, err := s.Store.GetSetting(ctx, SettingTTL)
	if err != nil || !ok {
		return err
	}
	if n, err := strconv.Atoi(v); err == nil {
		s.ttl.Store(int64(time.Duration(n) * time.Second))
	}
	return nil
}

func (s *Service) TTL() time.Duration { return time.Duration(s.ttl.Load()) }

// SetTTL validates, persists and applies a new cache lifetime.
func (s *Service) SetTTL(ctx context.Context, d time.Duration) error {
	if d < MinTTL || d > MaxTTL {
		return fmt.Errorf("%w: cache lifetime must be between %s and %s", ErrInvalid, MinTTL, MaxTTL)
	}
	if err := s.Store.SetSetting(ctx, SettingTTL, strconv.Itoa(int(d/time.Second))); err != nil {
		return err
	}
	s.ttl.Store(int64(d))
	return nil
}

func (s *Service) logf(f string, a ...any) {
	if s.Logf != nil {
		s.Logf(f, a...)
	}
}

const listKey = Prefix + "list"

func oneKey(name string) string { return Prefix + "one:" + strings.ToLower(name) }

// List returns all contexts, from Valkey when fresh.
func (s *Service) List(ctx context.Context) ([]store.Context, error) {
	if s.Cache != nil {
		if b, ok := s.Cache.Get(ctx, listKey); ok {
			var out []store.Context
			if json.Unmarshal(b, &out) == nil {
				return out, nil
			}
		}
	}
	out, err := s.Store.ListContexts(ctx)
	if err != nil {
		return nil, err
	}
	if s.Cache != nil {
		if b, err := json.Marshal(out); err == nil {
			s.Cache.Set(ctx, listKey, b, s.TTL())
		}
	}
	return out, nil
}

// Get returns one context (case-insensitive name), from Valkey when fresh.
func (s *Service) Get(ctx context.Context, name string) (*store.Context, error) {
	if s.Cache != nil {
		if b, ok := s.Cache.Get(ctx, oneKey(name)); ok {
			var c store.Context
			if json.Unmarshal(b, &c) == nil {
				return &c, nil
			}
		}
	}
	c, err := s.Store.GetContext(ctx, name)
	if err != nil {
		return nil, err
	}
	if s.Cache != nil {
		if b, err := json.Marshal(c); err == nil {
			s.Cache.Set(ctx, oneKey(name), b, s.TTL())
		}
	}
	return c, nil
}

// Normalize validates c and fills defaults.
func Normalize(c store.Context) (store.Context, error) {
	c.Name = strings.TrimSpace(c.Name)
	c.Description = strings.TrimSpace(c.Description)
	if !nameRe.MatchString(c.Name) {
		return c, fmt.Errorf("%w: a name is 1 to 63 letters, digits or dashes", ErrInvalid)
	}
	if len(c.Description) > maxDescription {
		return c, fmt.Errorf("%w: description is longer than %d characters", ErrInvalid, maxDescription)
	}
	if c.Color == "" {
		c.Color = DefaultColor
	}
	if !colorRe.MatchString(c.Color) {
		return c, fmt.Errorf("%w: color must look like #8b5cf6", ErrInvalid)
	}
	c.Color = strings.ToLower(c.Color)
	if c.Labels == nil {
		c.Labels = map[string]string{}
	}
	if len(c.Labels) > maxLabels {
		return c, fmt.Errorf("%w: at most %d labels", ErrInvalid, maxLabels)
	}
	for k, v := range c.Labels {
		if !keyRe.MatchString(k) {
			return c, fmt.Errorf("%w: label key %q must be letters, digits, '.', '_', '-' or '/'", ErrInvalid, k)
		}
		if len(v) > 63 {
			return c, fmt.Errorf("%w: label value for %q is longer than 63 characters", ErrInvalid, k)
		}
	}
	return c, nil
}

// ParseLabels reads "key=value" lines.
func ParseLabels(text string) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%w: label %q needs the form key=value", ErrInvalid, line)
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out, nil
}

func (s *Service) invalidate(ctx context.Context, name string) {
	if s.Cache != nil {
		s.Cache.Delete(ctx, listKey, oneKey(name))
	}
}

func (s *Service) Create(ctx context.Context, c store.Context) error {
	c, err := Normalize(c)
	if err != nil {
		return err
	}
	if err := s.Store.CreateContext(ctx, c); err != nil {
		return err
	}
	s.invalidate(ctx, c.Name)
	return nil
}

// Update changes description, color and labels. The name is fixed.
func (s *Service) Update(ctx context.Context, c store.Context) error {
	c, err := Normalize(c)
	if err != nil {
		return err
	}
	if err := s.Store.UpdateContext(ctx, c); err != nil {
		return err
	}
	s.invalidate(ctx, c.Name)
	return nil
}

func (s *Service) Delete(ctx context.Context, name string) error {
	if strings.EqualFold(name, DefaultName) {
		return fmt.Errorf("%w: the default context cannot be deleted", ErrInvalid)
	}
	if ps, err := s.Store.ListPaas(ctx, name); err != nil {
		return err
	} else if len(ps) > 0 {
		return fmt.Errorf("%w: this context still has %d PaaS; delete them first", ErrInvalid, len(ps))
	}
	if es, err := s.Store.ListEnvironments(ctx, name); err != nil {
		return err
	} else if len(es) > 0 {
		return fmt.Errorf("%w: this context still has %d environment(s); delete them first", ErrInvalid, len(es))
	}
	if err := s.Store.DeleteContext(ctx, name); err != nil {
		return err
	}
	s.invalidate(ctx, name)
	return nil
}

// ListEnvironments returns the environments of a context, by name.
func (s *Service) ListEnvironments(ctx context.Context, contextName string) ([]store.Environment, error) {
	return s.Store.ListEnvironments(ctx, contextName)
}

// CreateEnvironment validates and adds an environment to an existing context.
func (s *Service) CreateEnvironment(ctx context.Context, e store.Environment) error {
	e.Name = strings.TrimSpace(e.Name)
	e.Description = strings.TrimSpace(e.Description)
	if !nameRe.MatchString(e.Name) {
		return fmt.Errorf("%w: a name is 1 to 63 letters, digits or dashes", ErrInvalid)
	}
	if len(e.Description) > maxDescription {
		return fmt.Errorf("%w: description is longer than %d characters", ErrInvalid, maxDescription)
	}
	c, err := s.Get(ctx, e.Context)
	if err != nil {
		return err
	}
	e.Context = c.Name
	return s.Store.CreateEnvironment(ctx, e)
}

func (s *Service) DeleteEnvironment(ctx context.Context, contextName, name string) error {
	return s.Store.DeleteEnvironment(ctx, contextName, name)
}

// Refresh drops everything cached (contexts and fetched sources) so the next
// read comes from the source of truth. It reports an error if Valkey is down.
func (s *Service) Refresh(ctx context.Context) error {
	if s.Cache == nil {
		return errors.New("no cache configured")
	}
	if err := s.Cache.Clear(ctx, "shirimiri:"); err != nil {
		s.logf("cache refresh: %v", err)
		return errors.New("the cache (Valkey) is not reachable")
	}
	return nil
}

// CacheUp reports whether Valkey answers.
func (s *Service) CacheUp(ctx context.Context) bool { return s.Cache != nil && s.Cache.Healthy(ctx) }
