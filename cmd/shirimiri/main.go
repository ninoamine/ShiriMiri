// Command shirimiri installs Helm charts from Git, S3 or OCI with a Valkey cache.
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/ninoamine/shirimiri/internal/contexts"
	"github.com/ninoamine/shirimiri/internal/credbox"
	"github.com/ninoamine/shirimiri/internal/engine"
	"github.com/ninoamine/shirimiri/internal/kv"
	"github.com/ninoamine/shirimiri/internal/paas"
	"github.com/ninoamine/shirimiri/internal/server"
	"github.com/ninoamine/shirimiri/internal/store"
	"github.com/ninoamine/shirimiri/internal/web"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/ninoamine/shirimiri/internal/cache"
)

const usage = `usage:
  shirimiri render  <release> --chart <ref> [flags]   print rendered manifests
  shirimiri install <release> --chart <ref> [flags]   render and apply to the cluster
  shirimiri uninstall <release> [--namespace ns] [--dry-run]  delete what the release applied
  shirimiri serve [--addr :8080]                      run the API (needs SHIRIMIRI_TOKEN)
  shirimiri cache clear                               empty the local cache

chart/values refs: local path | oci://host/repo/chart:1.2.3 |
  git+https://host/org/repo.git?ref=v1&path=charts/app | s3://bucket/key | https://...
`

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("missing command")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	valkey := kv.New(os.Getenv("SHIRIMIRI_VALKEY_ADDR"), os.Getenv("SHIRIMIRI_VALKEY_PASSWORD"))
	c := cache.New(nil)
	if os.Getenv("SHIRIMIRI_VALKEY_ADDR") != "" {
		c.KV = valkey
	}
	defer c.Close()
	cmd := os.Args[1]
	if cmd == "serve" {
		return serve(c, valkey)
	}
	if cmd == "cache" {
		if len(os.Args) == 3 && os.Args[2] == "clear" {
			if c.KV == nil {
				return fmt.Errorf("SHIRIMIRI_VALKEY_ADDR is not set: there is no cache to clear")
			}
			return c.Clear()
		}
		return fmt.Errorf("usage: shirimiri cache clear")
	}
	if cmd == "uninstall" {
		return uninstall(ctx, c)
	}
	if cmd != "render" && cmd != "install" {
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", cmd)
	}
	if len(os.Args) < 3 {
		return fmt.Errorf("%s needs a release name", cmd)
	}
	release := os.Args[2]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	chart := fs.String("chart", "", "chart reference (required)")
	version := fs.String("version", "", "OCI chart version when the ref has no tag")
	ns := fs.String("namespace", "default", "target namespace")
	refresh := fs.Bool("refresh", false, "ignore cached entries")
	s3ep := fs.String("s3-endpoint", "", "S3 endpoint (default s3.amazonaws.com)")
	s3insecure := fs.Bool("s3-insecure", false, "use HTTP for the S3 endpoint")
	kubeVersion := fs.String("kube-version", "", "kube version to render for (render only; install uses the cluster)")
	createNS := fs.Bool("create-namespace", false, "create the target namespace if it does not exist")
	force := fs.Bool("force", false, "apply even if the rendered manifests are unchanged")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig path")
	kctx := fs.String("context", "", "kubeconfig context")
	var values, set multi
	fs.Var(&values, "values", "values ref (repeatable, later wins); any source type")
	fs.Var(&set, "set", "key=value override (repeatable)")
	if err := fs.Parse(os.Args[3:]); err != nil {
		return err
	}
	if *chart == "" {
		return fmt.Errorf("--chart is required")
	}
	e := &engine.Engine{Cache: c, Kubeconfig: *kubeconfig, KubeCtx: *kctx, S3Endpoint: *s3ep, S3Insecure: *s3insecure,
		Logf: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }}
	res, err := e.Install(ctx, engine.Request{Release: release, Chart: *chart, Version: *version, Namespace: *ns,
		Values: values, Set: set, Refresh: *refresh, Force: *force, CreateNamespace: *createNS, KubeVersion: *kubeVersion, RenderOnly: cmd == "render"})
	if res != nil {
		for _, d := range res.Applied {
			fmt.Println("applied", d)
		}
		for _, d := range res.Pruned {
			fmt.Println("pruned", d)
		}
	}
	if err != nil {
		return err
	}
	switch res.Status {
	case "rendered":
		fmt.Println(res.Manifest)
	case "unchanged":
		fmt.Printf("release %q unchanged, skipped (use --force to re-apply)\n", release)
	}
	return nil
}

func serve(c *cache.Cache, valkey *kv.Valkey) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	kubeconfig := fs.String("kubeconfig", os.Getenv("KUBECONFIG"), "kubeconfig path (empty: in-cluster)")
	kctx := fs.String("context", "", "kubeconfig context")
	s3ep := fs.String("s3-endpoint", "", "S3 endpoint")
	s3insecure := fs.Bool("s3-insecure", false, "use HTTP for the S3 endpoint")
	if err := fs.Parse(os.Args[2:]); err != nil {
		return err
	}
	dbURL := os.Getenv("SHIRIMIRI_DATABASE_URL")
	if dbURL == "" {
		return fmt.Errorf("SHIRIMIRI_DATABASE_URL is required (a PostgreSQL connection string)")
	}
	if os.Getenv("SHIRIMIRI_VALKEY_ADDR") == "" {
		return fmt.Errorf("SHIRIMIRI_VALKEY_ADDR is required (host:port of Valkey); the server still runs when Valkey is down")
	}
	var envTTL time.Duration
	if v := os.Getenv("SHIRIMIRI_CACHE_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("SHIRIMIRI_CACHE_TTL: %w", err)
		}
		envTTL = d
	}
	db, err := store.Open(context.Background(), dbURL)
	if err != nil {
		return err
	}
	defer db.Close()
	cs := contexts.New(db, valkey)
	cs.Logf = log.Printf
	if err := cs.LoadSettings(context.Background(), envTTL); err != nil {
		return err
	}
	e := &engine.Engine{Cache: c, Kubeconfig: *kubeconfig, KubeCtx: *kctx, S3Endpoint: *s3ep, S3Insecure: *s3insecure,
		Logf: func(f string, a ...any) { log.Printf(f, a...) }}
	h, err := server.New(e, os.Getenv("SHIRIMIRI_TOKEN"))
	if err != nil {
		return err
	}
	box, err := credbox.New(os.Getenv("SHIRIMIRI_SECRET_KEY"))
	if err != nil {
		return err
	}
	if box == nil {
		log.Printf("SHIRIMIRI_SECRET_KEY is not set: PaaS credentials cannot be stored (installs without credentials still work)")
	}
	ps := paas.New(db, box, e)
	ps.Logf = log.Printf
	if err := ps.Recover(context.Background()); err != nil {
		return err
	}
	go ps.RunCleaner(context.Background(), time.Hour)
	ui := web.New(db, cs, ps).Handler()
	top := http.NewServeMux()
	top.Handle("/v1/", h)
	top.Handle("/healthz", h)
	top.Handle("/", ui)
	log.Printf("listening on %s (UI at /, API at /v1)", *addr)
	return (&http.Server{Addr: *addr, Handler: top, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe()
}

func uninstall(ctx context.Context, c *cache.Cache) error {
	if len(os.Args) < 3 {
		return fmt.Errorf("uninstall needs a release name")
	}
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	ns := fs.String("namespace", "default", "release namespace")
	dry := fs.Bool("dry-run", false, "only list what would be deleted")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig path")
	kctx := fs.String("context", "", "kubeconfig context")
	if err := fs.Parse(os.Args[3:]); err != nil {
		return err
	}
	e := &engine.Engine{Cache: c, Kubeconfig: *kubeconfig, KubeCtx: *kctx}
	res, err := e.Uninstall(ctx, os.Args[2], *ns, *dry)
	if res != nil {
		verb := "deleted"
		if *dry {
			verb = "would delete"
		}
		for _, d := range res.Pruned {
			fmt.Println(verb, d)
		}
		for _, d := range res.Skipped {
			fmt.Println("kept   ", d, "(namespaces and CRDs are never deleted)")
		}
	}
	return err
}
