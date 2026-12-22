package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ninoamine/shirimiri/internal/kv"
)

func fillDir(tmp string) error {
	if err := os.MkdirAll(filepath.Join(tmp, "templates"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, "Chart.yaml"), []byte("name: x"), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(tmp, "templates", "a.yaml"), []byte("a: 1"), 0o644)
}

func TestRoundTripDirAndFile(t *testing.T) {
	c := &Cache{KV: kv.NewMemory(), Work: t.TempDir()}
	if _, ok := c.Lookup("k", 0); ok {
		t.Fatal("hit on empty cache")
	}
	if _, err := c.Store("k", fillDir); err != nil {
		t.Fatal(err)
	}
	p, ok := c.Lookup("k", 0)
	if !ok {
		t.Fatal("miss after store")
	}
	if b, err := os.ReadFile(filepath.Join(p, "templates", "a.yaml")); err != nil || string(b) != "a: 1" {
		t.Errorf("content: %q %v", b, err)
	}
	if _, err := c.Store("f", func(tmp string) error { return os.WriteFile(tmp, []byte("v"), 0o644) }); err != nil {
		t.Fatal(err)
	}
	p, ok = c.Lookup("f", 0)
	if b, _ := os.ReadFile(p); !ok || string(b) != "v" {
		t.Errorf("file entry: %v %q", ok, b)
	}
}

func TestTTLAndClear(t *testing.T) {
	m := kv.NewMemory()
	c := &Cache{KV: m, Work: t.TempDir()}
	_, _ = c.Store("k", fillDir)
	if _, ok := c.Lookup("k", time.Nanosecond); ok {
		time.Sleep(1100 * time.Millisecond) // stored timestamps have 1s resolution
		if _, ok := c.Lookup("k", time.Nanosecond); ok {
			t.Error("stale mutable entry served")
		}
	}
	if err := c.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Lookup("k", 0); ok {
		t.Error("entry survived Clear")
	}
}

func TestValkeyDownStillFetches(t *testing.T) {
	m := kv.NewMemory()
	m.Down = true
	c := &Cache{KV: m, Work: t.TempDir()}
	p, err := c.Store("k", fillDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p, "Chart.yaml")); err != nil {
		t.Error(err)
	}
	if _, ok := c.Lookup("k", 0); ok {
		t.Error("hit while down")
	}
	if (&Cache{Work: t.TempDir()}).Clear() != nil {
		t.Error("Clear without Valkey should be a no-op")
	}
}

func TestNothingOutsideWorkDir(t *testing.T) {
	work := t.TempDir()
	c := &Cache{KV: kv.NewMemory(), Work: work}
	_, _ = c.Store("k", fillDir)
	p, _ := c.Lookup("k", 0)
	if rel, err := filepath.Rel(work, p); err != nil || rel[0] == '.' {
		t.Errorf("entry %s is outside %s", p, work)
	}
}
