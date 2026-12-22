package kv

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// Memory is an in-process Cache for tests and for runs without Valkey.
type Memory struct {
	mu sync.Mutex
	m  map[string]memEntry
	// Down makes every operation behave as if Valkey were unreachable.
	Down bool
}

type memEntry struct {
	v   []byte
	exp time.Time
}

func NewMemory() *Memory { return &Memory{m: map[string]memEntry{}} }

func (c *Memory) Get(_ context.Context, key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if c.Down || !ok || (!e.exp.IsZero() && time.Now().After(e.exp)) {
		return nil, false
	}
	return append([]byte(nil), e.v...), true
}

func (c *Memory) Set(_ context.Context, key string, val []byte, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Down {
		return
	}
	e := memEntry{v: append([]byte(nil), val...)}
	if ttl > 0 {
		e.exp = time.Now().Add(ttl)
	}
	c.m[key] = e
}

func (c *Memory) Delete(_ context.Context, keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Down {
		return
	}
	for _, k := range keys {
		delete(c.m, k)
	}
}

func (c *Memory) Clear(_ context.Context, prefix string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Down {
		return errDown
	}
	for k := range c.m {
		if strings.HasPrefix(k, prefix) {
			delete(c.m, k)
		}
	}
	return nil
}

func (c *Memory) Healthy(context.Context) bool { return !c.Down }

// Len returns the number of stored keys.
func (c *Memory) Len() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.m) }

var errDown = errors.New("valkey unavailable")
