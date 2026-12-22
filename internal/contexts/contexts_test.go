package contexts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ninoamine/shirimiri/internal/kv"
	"github.com/ninoamine/shirimiri/internal/store"
)

func setup() (*Service, *store.Memory, *kv.Memory) {
	db, c := store.NewMemory(), kv.NewMemory()
	return New(db, c), db, c
}

func TestNameRules(t *testing.T) {
	for name, ok := range map[string]bool{"development": true, "Prod-2": true, "a": true, "": false, "has space": false,
		"under_score": false, "dot.name": false, "é": false, "-x-": true} {
		_, err := Normalize(store.Context{Name: name})
		if (err == nil) != ok {
			t.Errorf("name %q: err=%v, want ok=%v", name, err, ok)
		}
	}
}

func TestNormalizeColorLabels(t *testing.T) {
	if _, err := Normalize(store.Context{Name: "a", Color: "yellow"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad color accepted: %v", err)
	}
	c, err := Normalize(store.Context{Name: "a"})
	if err != nil || c.Color != DefaultColor || c.Labels == nil {
		t.Errorf("defaults: %+v %v", c, err)
	}
	if _, err := Normalize(store.Context{Name: "a", Labels: map[string]string{"bad key": "v"}}); err == nil {
		t.Error("bad label key accepted")
	}
	if l, err := ParseLabels("tier=prod\n\n team = eu \n"); err != nil || l["tier"] != "prod" || l["team"] != "eu" {
		t.Errorf("ParseLabels: %v %v", l, err)
	}
	if _, err := ParseLabels("novalue"); err == nil {
		t.Error("line without = accepted")
	}
}

func TestUniqueCaseInsensitive(t *testing.T) {
	s, _, _ := setup()
	ctx := context.Background()
	if err := s.Create(ctx, store.Context{Name: "Production"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, store.Context{Name: "production"}); !errors.Is(err, store.ErrExists) {
		t.Errorf("duplicate: %v", err)
	}
}

func TestReadThroughAndInvalidation(t *testing.T) {
	s, db, c := setup()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := s.List(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if db.Reads != 1 {
		t.Errorf("3 lists hit the database %d times, want 1", db.Reads)
	}
	if err := s.Create(ctx, store.Context{Name: "quality"}); err != nil {
		t.Fatal(err)
	}
	l, _ := s.List(ctx)
	if len(l) != 2 {
		t.Errorf("list after create has %d entries, want 2 (cache not invalidated)", len(l))
	}
	if _, err := s.Get(ctx, "quality"); err != nil {
		t.Fatal(err)
	}
	reads := db.Reads
	_, _ = s.Get(ctx, "QUALITY")
	if db.Reads != reads {
		t.Error("second get was not served from cache")
	}
	if err := s.Update(ctx, store.Context{Name: "quality", Description: "qa"}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(ctx, "quality")
	if got.Description != "qa" {
		t.Errorf("stale read after update: %q", got.Description)
	}
	if c.Len() == 0 {
		t.Error("nothing cached")
	}
}

func TestWorksWhenValkeyDown(t *testing.T) {
	s, _, c := setup()
	c.Down = true
	ctx := context.Background()
	if err := s.Create(ctx, store.Context{Name: "dev"}); err != nil {
		t.Fatal(err)
	}
	l, err := s.List(ctx)
	if err != nil || len(l) != 2 {
		t.Fatalf("list: %v %v", l, err)
	}
	if s.CacheUp(ctx) {
		t.Error("cache reported up")
	}
	if err := s.Refresh(ctx); err == nil {
		t.Error("refresh should report that Valkey is unreachable")
	}
}

func TestDefaultCannotBeDeleted(t *testing.T) {
	s, _, _ := setup()
	if err := s.Delete(context.Background(), "Default"); !errors.Is(err, ErrInvalid) {
		t.Errorf("deleted default: %v", err)
	}
	_ = s.Create(context.Background(), store.Context{Name: "tmp"})
	if err := s.Delete(context.Background(), "tmp"); err != nil {
		t.Error(err)
	}
	if _, err := s.Get(context.Background(), "tmp"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleted context still readable: %v", err)
	}
}

func TestRefreshAndTTL(t *testing.T) {
	s, db, c := setup()
	ctx := context.Background()
	_, _ = s.List(ctx)
	if err := s.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if c.Len() != 0 {
		t.Error("refresh left keys behind")
	}
	_, _ = s.List(ctx)
	if db.Reads != 2 {
		t.Errorf("reads=%d, want 2 after refresh", db.Reads)
	}
	if err := s.SetTTL(ctx, time.Second); !errors.Is(err, ErrInvalid) {
		t.Errorf("1s ttl accepted: %v", err)
	}
	if err := s.SetTTL(ctx, 2*time.Minute); err != nil || s.TTL() != 2*time.Minute {
		t.Errorf("SetTTL: %v %v", err, s.TTL())
	}
	s2 := New(db, c)
	if err := s2.LoadSettings(ctx, time.Hour); err != nil || s2.TTL() != 2*time.Minute {
		t.Errorf("persisted ttl should beat env default: %v %v", err, s2.TTL())
	}
}
