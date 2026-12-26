package store

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// Memory is an in-process Store used by unit tests.
type Memory struct {
	mu       sync.Mutex
	ctxs     map[string]Context
	users    []User
	sessions map[string]int64
	settings map[string]string
	paas     []Paas
	envs     []Environment
	Reads    int // number of ListContexts/GetContext calls, to prove cache hits
}

func NewMemory() *Memory {
	return &Memory{ctxs: map[string]Context{"default": {Name: "default", Color: "#8b5cf6", Labels: map[string]string{}}},
		sessions: map[string]int64{}, settings: map[string]string{}}
}

func (m *Memory) Ping(context.Context) error { return nil }

func (m *Memory) ListContexts(context.Context) ([]Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Reads++
	out := []Context{}
	for _, c := range m.ctxs {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func (m *Memory) GetContext(_ context.Context, name string) (*Context, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Reads++
	c, ok := m.ctxs[strings.ToLower(name)]
	if !ok {
		return nil, ErrNotFound
	}
	return &c, nil
}

func (m *Memory) CreateContext(_ context.Context, c Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := strings.ToLower(c.Name)
	if _, ok := m.ctxs[k]; ok {
		return ErrExists
	}
	c.CreatedAt, c.UpdatedAt = time.Now(), time.Now()
	m.ctxs[k] = c
	return nil
}

func (m *Memory) UpdateContext(_ context.Context, c Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := strings.ToLower(c.Name)
	old, ok := m.ctxs[k]
	if !ok {
		return ErrNotFound
	}
	c.Name, c.CreatedAt, c.UpdatedAt = old.Name, old.CreatedAt, time.Now()
	m.ctxs[k] = c
	return nil
}

func (m *Memory) DeleteContext(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := strings.ToLower(name)
	if _, ok := m.ctxs[k]; !ok {
		return ErrNotFound
	}
	delete(m.ctxs, k)
	return nil
}

func (m *Memory) CreateFirstUser(_ context.Context, name, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.users) > 0 {
		return ErrExists
	}
	m.users = append(m.users, User{ID: 1, Name: name, Hash: hash})
	return nil
}

func (m *Memory) CountUsers(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.users), nil
}

func (m *Memory) UserByName(_ context.Context, name string) (*User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if strings.EqualFold(u.Name, name) {
			return &u, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) CreateSession(_ context.Context, h []byte, uid int64, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[string(h)] = uid
	return nil
}

func (m *Memory) SessionUser(_ context.Context, h []byte) (*User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.sessions[string(h)]
	if !ok {
		return nil, ErrNotFound
	}
	for _, u := range m.users {
		if u.ID == id {
			return &u, nil
		}
	}
	return nil, ErrNotFound
}

func (m *Memory) DeleteSession(_ context.Context, h []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, string(h))
	return nil
}

func (m *Memory) GetSetting(_ context.Context, k string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.settings[k]
	return v, ok, nil
}

func (m *Memory) SetSetting(_ context.Context, k, v string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settings[k] = v
	return nil
}

func (m *Memory) ListPaas(_ context.Context, c string) ([]Paas, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Paas{}
	for _, p := range m.paas {
		if strings.EqualFold(p.Context, c) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func (m *Memory) find(c, t, n string) int {
	for i, p := range m.paas {
		if strings.EqualFold(p.Context, c) && p.Type == t && strings.EqualFold(p.Name, n) {
			return i
		}
	}
	return -1
}

func (m *Memory) GetPaas(_ context.Context, c, t, n string) (*Paas, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := m.find(c, t, n); i >= 0 {
		p := m.paas[i]
		return &p, nil
	}
	return nil, ErrNotFound
}

func (m *Memory) CreatePaas(_ context.Context, p Paas) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.find(p.Context, p.Type, p.Name) >= 0 {
		return ErrExists
	}
	p.ID, p.CreatedAt, p.UpdatedAt = int64(len(m.paas)+1), time.Now(), time.Now()
	m.paas = append(m.paas, p)
	return nil
}

func (m *Memory) UpdatePaas(_ context.Context, p Paas) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.find(p.Context, p.Type, p.Name)
	if i < 0 {
		return ErrNotFound
	}
	p.ID, p.CreatedAt, p.UpdatedAt = m.paas[i].ID, m.paas[i].CreatedAt, time.Now()
	m.paas[i] = p
	return nil
}

func (m *Memory) DeletePaas(_ context.Context, c, t, n string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.find(c, t, n)
	if i < 0 {
		return ErrNotFound
	}
	m.paas = append(m.paas[:i], m.paas[i+1:]...)
	return nil
}

func (m *Memory) InterruptedPaas(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.paas {
		if m.paas[i].Status == "installing" {
			m.paas[i].Status = "failed"
		}
	}
	return nil
}

func (m *Memory) ListEnvironments(_ context.Context, c string) ([]Environment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Environment{}
	for _, e := range m.envs {
		if strings.EqualFold(e.Context, c) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func (m *Memory) findEnv(c, n string) int {
	for i, e := range m.envs {
		if strings.EqualFold(e.Context, c) && strings.EqualFold(e.Name, n) {
			return i
		}
	}
	return -1
}

func (m *Memory) CreateEnvironment(_ context.Context, e Environment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.findEnv(e.Context, e.Name) >= 0 {
		return ErrExists
	}
	e.CreatedAt = time.Now()
	m.envs = append(m.envs, e)
	return nil
}

func (m *Memory) DeleteEnvironment(_ context.Context, c, n string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.findEnv(c, n)
	if i < 0 {
		return ErrNotFound
	}
	m.envs = append(m.envs[:i], m.envs[i+1:]...)
	return nil
}
