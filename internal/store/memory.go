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
	Reads    int // number of ListContexts/GetContext calls, to prove cache hits
}

func NewMemory() *Memory {
	return &Memory{ctxs: map[string]Context{"default": {Name: "default", Color: "#3b82f6", Labels: map[string]string{}}},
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
