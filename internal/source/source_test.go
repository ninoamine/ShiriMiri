package source

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/ninoamine/shirimiri/internal/cache"
	"github.com/ninoamine/shirimiri/internal/kv"
	"github.com/ninoamine/shirimiri/internal/render"
)

const chartDir = "../../testdata/chart"

func tgz(t *testing.T) []byte {
	t.Helper()
	f := filepath.Join(t.TempDir(), "c.tgz")
	out, _ := os.Create(f)
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	_ = filepath.Walk(chartDir, func(p string, i os.FileInfo, err error) error {
		if err != nil || i.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(chartDir, p)
		b, _ := os.ReadFile(p)
		_ = tw.WriteHeader(&tar.Header{Name: "demo/" + rel, Mode: 0o644, Size: int64(len(b))})
		_, _ = tw.Write(b)
		return nil
	})
	tw.Close()
	gz.Close()
	out.Close()
	b, _ := os.ReadFile(f)
	return b
}

func TestHTTPChartIsCached(t *testing.T) {
	var hits int32
	data := tgz(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	o := Options{Cache: &cache.Cache{KV: kv.NewMemory(), Work: t.TempDir()}}
	for i := 0; i < 3; i++ {
		p, err := Resolve(context.Background(), srv.URL+"/demo-0.1.0.tgz", o)
		if err != nil {
			t.Fatal(err)
		}
		m, err := render.Render(context.Background(), render.Input{ChartPath: p, ReleaseName: "r", Namespace: "ns", Set: []string{"replicas=3"}})
		if err != nil {
			t.Fatal(err)
		}
		if want := `replicas: "3"`; !contains(m, want) {
			t.Fatalf("manifest missing %q:\n%s", want, m)
		}
	}
	if hits != 1 {
		t.Fatalf("expected 1 download, got %d", hits)
	}
	o.Refresh = true
	if _, err := Resolve(context.Background(), srv.URL+"/demo-0.1.0.tgz", o); err != nil || hits != 2 {
		t.Fatalf("refresh should re-download: err=%v hits=%d", err, hits)
	}
}

func TestGitChartAndSeparateValues(t *testing.T) {
	repo := t.TempDir()
	r, err := git.PlainInit(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.CopyFS(filepath.Join(repo, "charts", "demo"), os.DirFS(chartDir))
	_ = os.WriteFile(filepath.Join(repo, "prod.yaml"), []byte("replicas: 5\n"), 0o644)
	w, _ := r.Worktree()
	_, _ = w.Add(".")
	if _, err := w.Commit("init", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@t"}}); err != nil {
		t.Fatal(err)
	}
	o := Options{Cache: &cache.Cache{KV: kv.NewMemory(), Work: t.TempDir()}}
	ctx := context.Background()
	chart, err := Resolve(ctx, "git+file://"+repo+"?path=charts/demo", o)
	if err != nil {
		t.Fatal(err)
	}
	vals, err := Resolve(ctx, "git+file://"+repo+"?path=prod.yaml", o)
	if err != nil {
		t.Fatal(err)
	}
	m, err := render.Render(ctx, render.Input{ChartPath: chart, ReleaseName: "r", Namespace: "ns", ValueFiles: []string{vals}})
	if err != nil || !contains(m, `replicas: "5"`) {
		t.Fatalf("err=%v\n%s", err, m)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }
