// Package cache is a small on-disk content cache keyed by a canonical source
// string, so a chart or values file is only fetched once.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"time"
)

// Cache stores one entry per key under Root. Entries are written atomically
// (fetch into a temp path, then rename) so a crash never leaves a half entry.
type Cache struct {
	Root string
}

// Default returns a cache under the user's cache directory.
func Default() (*Cache, error) {
	d, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	return &Cache{Root: filepath.Join(d, "shirimiri")}, nil
}

// Path returns where the entry for key lives (it may not exist).
func (c *Cache) Path(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(c.Root, "entries", hex.EncodeToString(sum[:]))
}

// Lookup returns the entry path if present and fresh. ttl <= 0 means the
// entry never expires (immutable sources such as a pinned version).
func (c *Cache) Lookup(key string, ttl time.Duration) (string, bool) {
	p := c.Path(key)
	st, err := os.Stat(p)
	if err != nil {
		return "", false
	}
	if ttl > 0 && time.Since(st.ModTime()) > ttl {
		return "", false
	}
	return p, true
}

// Store runs fill with a temporary path, then atomically publishes it as the
// entry for key. fill must create a file or a directory at the given path.
func (c *Cache) Store(key string, fill func(tmp string) error) (string, error) {
	final := c.Path(key)
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp(filepath.Dir(final), ".tmp-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)
	tmp := filepath.Join(tmpDir, "entry")
	if err := fill(tmp); err != nil {
		return "", err
	}
	_ = os.RemoveAll(final)
	if err := os.Rename(tmp, final); err != nil {
		return "", err
	}
	return final, nil
}

// Clear removes every entry.
func (c *Cache) Clear() error { return os.RemoveAll(c.Root) }
