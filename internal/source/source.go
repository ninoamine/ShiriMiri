// Package source resolves a chart or values reference to a local path,
// using the cache so remote sources are only pulled when needed.
//
// Supported references:
//
//	./dir, /abs/path, file.tgz        local (never cached)
//	oci://host/repo/chart:1.2.3       OCI registry (use Options.Version if no tag)
//	git+https://host/org/repo.git?ref=v1.0&path=charts/app
//	s3://bucket/key/chart-1.0.0.tgz   S3 or S3-compatible object
//	https://host/chart-1.0.0.tgz      plain HTTP(S) download
package source

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"helm.sh/helm/v3/pkg/registry"

	"github.com/ninoamine/shirimiri/internal/cache"
)

// MutableTTL is how long a mutable reference (branch, "latest", S3 key,
// HTTP URL) is trusted before being fetched again.
const MutableTTL = 5 * time.Minute

// Options tune resolution.
type Options struct {
	Cache      *cache.Cache
	Version    string // OCI chart version when the ref carries no tag
	Refresh    bool   // ignore cached entries
	S3Endpoint string // e.g. minio.local:9000; default s3.amazonaws.com
	S3Insecure bool   // plain HTTP to the S3 endpoint
	S3Region   string
	Logf       func(format string, args ...any)
}

func (o *Options) logf(f string, a ...any) {
	if o.Logf != nil {
		o.Logf(f, a...)
	}
}

var (
	semverRe = regexp.MustCompile(`^v?\d+\.\d+\.\d+([-+].*)?$`)
	shaRe    = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Resolve returns a local path (file or directory) for ref.
func Resolve(ctx context.Context, ref string, o Options) (string, error) {
	switch {
	case strings.HasPrefix(ref, "oci://"):
		return resolveOCI(ctx, ref, o)
	case strings.HasPrefix(ref, "git+"):
		return resolveGit(ctx, ref, o)
	case strings.HasPrefix(ref, "s3://"):
		return resolveS3(ctx, ref, o)
	case strings.HasPrefix(ref, "https://"), strings.HasPrefix(ref, "http://"):
		return resolveHTTP(ctx, ref, o)
	default:
		if _, err := os.Stat(ref); err != nil {
			return "", fmt.Errorf("local source %q: %w", ref, err)
		}
		return ref, nil
	}
}

// cached wraps lookup + store with logging.
func cached(o Options, key string, ttl time.Duration, fill func(tmp string) error) (string, error) {
	if o.Cache == nil {
		return "", fmt.Errorf("no cache configured")
	}
	if !o.Refresh {
		if p, ok := o.Cache.Lookup(key, ttl); ok {
			o.logf("cache hit  %s", key)
			return p, nil
		}
	}
	o.logf("cache miss %s (fetching)", key)
	return o.Cache.Store(key, fill)
}

func resolveOCI(ctx context.Context, ref string, o Options) (string, error) {
	r := strings.TrimPrefix(ref, "oci://")
	last := r[strings.LastIndex(r, "/")+1:]
	if !strings.Contains(last, ":") && o.Version != "" {
		r += ":" + o.Version
	}
	tag := ""
	if i := strings.LastIndex(r, ":"); i > strings.LastIndex(r, "/") {
		tag = r[i+1:]
	}
	ttl := MutableTTL
	if semverRe.MatchString(tag) {
		ttl = 0 // pinned version: immutable by convention
	}
	return cached(o, "oci://"+r, ttl, func(tmp string) error {
		rc, err := registry.NewClient()
		if err != nil {
			return err
		}
		res, err := rc.Pull(r, registry.PullOptWithChart(true))
		if err != nil {
			return fmt.Errorf("oci pull %s: %w", r, err)
		}
		return os.WriteFile(tmp, res.Chart.Data, 0o644)
	})
}

func resolveGit(ctx context.Context, ref string, o Options) (string, error) {
	u, err := url.Parse(strings.TrimPrefix(ref, "git+"))
	if err != nil {
		return "", err
	}
	q := u.Query()
	gitRef, sub := q.Get("ref"), q.Get("path")
	u.RawQuery = ""
	repo := u.String()
	ttl := MutableTTL
	if shaRe.MatchString(gitRef) || semverRe.MatchString(gitRef) {
		ttl = 0
	}
	// The cache entry is the whole shallow checkout; the sub path is joined after.
	dir, err := cached(o, "git+"+repo+"#"+gitRef, ttl, func(tmp string) error {
		opts := &git.CloneOptions{URL: repo, Depth: 1, SingleBranch: true}
		if gitRef != "" && !shaRe.MatchString(gitRef) {
			// Try as tag, then as branch.
			opts.ReferenceName = plumbing.NewTagReferenceName(gitRef)
			if _, err := git.PlainCloneContext(ctx, tmp, false, opts); err == nil {
				return os.RemoveAll(filepath.Join(tmp, ".git"))
			}
			_ = os.RemoveAll(tmp)
			opts.ReferenceName = plumbing.NewBranchReferenceName(gitRef)
		}
		if shaRe.MatchString(gitRef) {
			opts.Depth, opts.SingleBranch = 0, false // a commit needs history to be reachable
		}
		wt, err := git.PlainCloneContext(ctx, tmp, false, opts)
		if err != nil {
			return fmt.Errorf("git clone %s: %w", repo, err)
		}
		if shaRe.MatchString(gitRef) {
			w, _ := wt.Worktree()
			if err := w.Checkout(&git.CheckoutOptions{Hash: plumbing.NewHash(gitRef)}); err != nil {
				return err
			}
		}
		return os.RemoveAll(filepath.Join(tmp, ".git")) // drop history; keep only files
	})
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, filepath.Clean("/"+sub))
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("path %q not found in %s: %w", sub, repo, err)
	}
	return p, nil
}

func resolveS3(ctx context.Context, ref string, o Options) (string, error) {
	u, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	bucket, key := u.Host, strings.TrimPrefix(u.Path, "/")
	endpoint := o.S3Endpoint
	if endpoint == "" {
		endpoint = "s3.amazonaws.com"
	}
	return cached(o, "s3://"+endpoint+"/"+bucket+"/"+key, MutableTTL, func(tmp string) error {
		creds := credentials.NewChainCredentials([]credentials.Provider{
			&credentials.EnvAWS{}, &credentials.EnvMinio{}, &credentials.IAM{},
		})
		c, err := minio.New(endpoint, &minio.Options{Creds: creds, Secure: !o.S3Insecure, Region: o.S3Region})
		if err != nil {
			return err
		}
		return c.FGetObject(ctx, bucket, key, tmp, minio.GetObjectOptions{})
	})
}

func resolveHTTP(ctx context.Context, ref string, o Options) (string, error) {
	return cached(o, ref, MutableTTL, func(tmp string) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("GET %s: %s", ref, resp.Status)
		}
		f, err := os.Create(tmp)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(f, resp.Body)
		return err
	})
}
