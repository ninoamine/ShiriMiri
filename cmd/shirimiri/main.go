// Command shirimiri installs Helm charts from Git, S3 or OCI with a local cache.
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/ninoamine/shirimiri/internal/engine"
	"github.com/ninoamine/shirimiri/internal/server"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"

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
	c, err := cache.Default()
	if err != nil {
		return err
	}
	cmd := os.Args[1]
	if cmd == "serve" {
		return serve(c)
	}
	if cmd == "cache" {
		if len(os.Args) == 3 && os.Args[2] == "clear" {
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

func serve(c *cache.Cache) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	kubeconfig := fs.String("kubeconfig", os.Getenv("KUBECONFIG"), "kubeconfig path (empty: in-cluster)")
	kctx := fs.String("context", "", "kubeconfig context")
	s3ep := fs.String("s3-endpoint", "", "S3 endpoint")
	s3insecure := fs.Bool("s3-insecure", false, "use HTTP for the S3 endpoint")
	if err := fs.Parse(os.Args[2:]); err != nil {
		return err
	}
	if d := os.Getenv("SHIRIMIRI_DATA"); d != "" {
		c.Root = d + "/cache"
	}
	e := &engine.Engine{Cache: c, Kubeconfig: *kubeconfig, KubeCtx: *kctx, S3Endpoint: *s3ep, S3Insecure: *s3insecure,
		Logf: func(f string, a ...any) { log.Printf(f, a...) }}
	h, err := server.New(e, os.Getenv("SHIRIMIRI_TOKEN"))
	if err != nil {
		return err
	}
	log.Printf("listening on %s, cache at %s", *addr, c.Root)
	return http.ListenAndServe(*addr, h)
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
