// Package cache holds fetched charts and values files in Valkey, keyed by a
// canonical source string, so a source is only fetched once. Nothing is cached
// on disk: callers need a path, so a hit is unpacked into a short-lived working
// directory that is swept after a few minutes.
package cache

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ninoamine/shirimiri/internal/kv"
)

// Prefix is the Valkey key prefix of every chart entry.
const Prefix = "shirimiri:src:"

// MaxEntry is the largest compressed entry stored; bigger ones are used once
// and not cached.
const MaxEntry = 128 << 20

const workTTL = 10 * time.Minute

// Cache is safe for concurrent use. KV may be nil, which means "never cached".
type Cache struct {
	KV kv.Cache
	// Work is where entries are unpacked. Empty means a temp dir created on first use.
	Work string

	mu sync.Mutex
}

func New(c kv.Cache) *Cache { return &Cache{KV: c} }

func key(k string) string {
	sum := sha256.Sum256([]byte(k))
	return Prefix + hex.EncodeToString(sum[:])
}

// workDir returns a fresh directory for one entry and sweeps old ones.
func (c *Cache) workDir() (string, error) {
	c.mu.Lock()
	if c.Work == "" {
		d, err := os.MkdirTemp("", "shirimiri-work-")
		if err != nil {
			c.mu.Unlock()
			return "", err
		}
		c.Work = d
	}
	root := c.Work
	c.mu.Unlock()
	if es, err := os.ReadDir(root); err == nil {
		for _, e := range es {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > workTTL {
				_ = os.RemoveAll(filepath.Join(root, e.Name()))
			}
		}
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	return os.MkdirTemp(root, "e-")
}

// Lookup returns a path holding the entry if it is cached and fresh. ttl <= 0
// means the entry never expires (immutable sources such as a pinned version).
func (c *Cache) Lookup(k string, ttl time.Duration) (string, bool) {
	if c.KV == nil {
		return "", false
	}
	b, ok := c.KV.Get(context.Background(), key(k))
	if !ok || len(b) < 8 {
		return "", false
	}
	stored := time.Unix(int64(binary.BigEndian.Uint64(b[:8])), 0)
	if ttl > 0 && time.Since(stored) > ttl {
		return "", false
	}
	dir, err := c.workDir()
	if err != nil {
		return "", false
	}
	if err := untar(b[8:], dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", false
	}
	return filepath.Join(dir, "entry"), true
}

// Store runs fill with a temporary path, publishes the result to Valkey when
// possible, and returns a local path to it. fill must create a file or a
// directory at the given path.
func (c *Cache) Store(k string, fill func(tmp string) error) (string, error) {
	dir, err := c.workDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "entry")
	if err := fill(p); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if c.KV != nil {
		if blob, err := tarGz(p); err == nil && len(blob) <= MaxEntry {
			hdr := make([]byte, 8)
			binary.BigEndian.PutUint64(hdr, uint64(time.Now().Unix()))
			c.KV.Set(context.Background(), key(k), append(hdr, blob...), 0)
		}
	}
	return p, nil
}

// Clear removes every cached entry.
func (c *Cache) Clear() error {
	if c.KV == nil {
		return nil
	}
	return c.KV.Clear(context.Background(), Prefix)
}

func tarGz(path string) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	base := filepath.Dir(path)
	err := filepath.Walk(path, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil // skip symlinks and specials
		}
		rel, _ := filepath.Rel(base, p)
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func untar(blob []byte, dest string) error {
	gz, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dest, filepath.FromSlash(h.Name))
		if rel, err := filepath.Rel(dest, target); err != nil || rel == ".." || len(rel) > 2 && rel[:3] == "../" {
			return fmt.Errorf("bad entry path %q", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o777|0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			f.Close()
		}
	}
}

// Close removes the working directory.
func (c *Cache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Work != "" {
		_ = os.RemoveAll(c.Work)
	}
}
