// Package kv is a best-effort cache in Valkey. Every failure is reported to the
// caller as a miss or a dropped write, never as something that must stop work.
package kv

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/valkey-io/valkey-go"
)

// Cache is the small surface the service needs.
type Cache interface {
	Get(ctx context.Context, key string) ([]byte, bool)
	Set(ctx context.Context, key string, val []byte, ttl time.Duration)
	Delete(ctx context.Context, keys ...string)
	// Clear removes every key that starts with prefix.
	Clear(ctx context.Context, prefix string) error
	// Healthy reports whether Valkey answered a ping just now.
	Healthy(ctx context.Context) bool
}

// Valkey connects lazily and reconnects after failures, so the server starts
// and keeps working whether or not Valkey is up.
type Valkey struct {
	addr, password string
	mu             sync.Mutex
	c              valkey.Client
	retryAt        time.Time
}

func New(addr, password string) *Valkey { return &Valkey{addr: addr, password: password} }

const (
	dialTimeout = 400 * time.Millisecond
	opTimeout   = 3 * time.Second
)

func (v *Valkey) client() valkey.Client {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.c != nil {
		return v.c
	}
	if time.Now().Before(v.retryAt) {
		return nil
	}
	c, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:       []string{v.addr},
		Password:          v.password,
		DisableCache:      true,
		ConnWriteTimeout:  opTimeout,
		Dialer:            dialer(),
		ForceSingleClient: true,
	})
	if err != nil {
		v.retryAt = time.Now().Add(5 * time.Second)
		return nil
	}
	v.c = c
	return c
}

func (v *Valkey) fail(err error) {
	if err == nil || valkey.IsValkeyNil(err) {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.c != nil && !errors.Is(err, context.Canceled) {
		v.c.Close()
		v.c = nil
		v.retryAt = time.Now().Add(5 * time.Second)
	}
}

func (v *Valkey) Get(ctx context.Context, key string) ([]byte, bool) {
	c := v.client()
	if c == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	b, err := c.Do(ctx, c.B().Get().Key(key).Build()).AsBytes()
	if err != nil {
		v.fail(err)
		return nil, false
	}
	return b, true
}

func (v *Valkey) Set(ctx context.Context, key string, val []byte, ttl time.Duration) {
	c := v.client()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	cmd := c.B().Set().Key(key).Value(valkey.BinaryString(val))
	if ttl > 0 {
		v.fail(c.Do(ctx, cmd.Ex(ttl).Build()).Error())
		return
	}
	v.fail(c.Do(ctx, cmd.Build()).Error())
}

func (v *Valkey) Delete(ctx context.Context, keys ...string) {
	c := v.client()
	if c == nil || len(keys) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	v.fail(c.Do(ctx, c.B().Del().Key(keys...).Build()).Error())
}

func (v *Valkey) Clear(ctx context.Context, prefix string) error {
	c := v.client()
	if c == nil {
		return errors.New("valkey unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var cursor uint64
	for {
		e, err := c.Do(ctx, c.B().Scan().Cursor(cursor).Match(prefix+"*").Count(200).Build()).AsScanEntry()
		if err != nil {
			v.fail(err)
			return err
		}
		if len(e.Elements) > 0 {
			if err := c.Do(ctx, c.B().Del().Key(e.Elements...).Build()).Error(); err != nil {
				v.fail(err)
				return err
			}
		}
		if cursor = e.Cursor; cursor == 0 {
			return nil
		}
	}
}

func (v *Valkey) Healthy(ctx context.Context) bool {
	c := v.client()
	if c == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	err := c.Do(ctx, c.B().Ping().Build()).Error()
	v.fail(err)
	return err == nil
}
