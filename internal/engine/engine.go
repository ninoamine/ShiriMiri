// Package engine is the one install pipeline shared by the CLI and the server:
// resolve sources (cached), render, skip if unchanged, apply, record hash.
package engine

import (
	"context"
	"fmt"

	"github.com/ninoamine/shirimiri/internal/apply"
	"github.com/ninoamine/shirimiri/internal/cache"
	"github.com/ninoamine/shirimiri/internal/render"
	"github.com/ninoamine/shirimiri/internal/source"
	"k8s.io/client-go/rest"
)

// Request is one install. JSON tags double as the server API.
type Request struct {
	Release         string   `json:"release"`
	Chart           string   `json:"chart"`
	Version         string   `json:"version,omitempty"`
	Namespace       string   `json:"namespace,omitempty"`
	Values          []string `json:"values,omitempty"`
	Set             []string `json:"set,omitempty"`
	Refresh         bool     `json:"refresh,omitempty"`
	Force           bool     `json:"force,omitempty"`
	CreateNamespace bool     `json:"createNamespace,omitempty"` // opt-in: create the namespace if missing
	KubeVersion     string   `json:"kubeVersion,omitempty"`     // render-only override, e.g. 1.31.0
	RenderOnly      bool     `json:"renderOnly,omitempty"`

	// Set by in-process callers only (never from the API): per-request source
	// credentials and S3 endpoint, replacing the environment-based ones.
	Cluster    *rest.Config `json:"-"` // the cluster to install into; nil: the engine's own kubeconfig
	Auth       *source.Auth `json:"-"`
	S3Endpoint string       `json:"-"`
	S3Insecure bool         `json:"-"`
}

// Result describes what happened.
type Result struct {
	Status   string   `json:"status"` // rendered | applied | unchanged
	Hash     string   `json:"hash"`
	Applied  []string `json:"applied,omitempty"`
	Pruned   []string `json:"pruned,omitempty"`   // objects removed because the chart no longer renders them
	Skipped  []string `json:"skipped,omitempty"`  // namespaces/CRDs that are never deleted
	Manifest string   `json:"manifest,omitempty"` // only when RenderOnly
}

// Engine holds settings that are fixed for a process.
type Engine struct {
	Cache      *cache.Cache
	Kubeconfig string
	KubeCtx    string
	S3Endpoint string
	S3Insecure bool
	Logf       func(string, ...any)
}

// Install runs the pipeline.
func (e *Engine) Install(ctx context.Context, r Request) (*Result, error) {
	if r.Release == "" || r.Chart == "" {
		return nil, fmt.Errorf("release and chart are required")
	}
	if r.Namespace == "" {
		r.Namespace = "default"
	}
	if r.Cluster != nil {
		ctx = apply.WithConfig(ctx, r.Cluster)
	}
	so := source.Options{Cache: e.Cache, Version: r.Version, Refresh: r.Refresh,
		S3Endpoint: e.S3Endpoint, S3Insecure: e.S3Insecure, Auth: source.AuthFromEnv(), Logf: e.Logf}
	if r.Auth != nil {
		so.Auth = *r.Auth
	}
	if r.S3Endpoint != "" {
		so.S3Endpoint, so.S3Insecure = r.S3Endpoint, r.S3Insecure
	}
	chartPath, err := source.Resolve(ctx, r.Chart, so)
	if err != nil {
		return nil, err
	}
	var vfiles []string
	for _, v := range r.Values {
		p, err := source.Resolve(ctx, v, so)
		if err != nil {
			return nil, err
		}
		vfiles = append(vfiles, p)
	}
	in := render.Input{ChartPath: chartPath, ReleaseName: r.Release,
		Namespace: r.Namespace, ValueFiles: vfiles, Set: r.Set, KubeVersion: r.KubeVersion}
	if !r.RenderOnly { // render for the cluster the manifests will be applied to
		kv, apis, err := apply.Capabilities(ctx, e.Kubeconfig, e.KubeCtx)
		if err != nil {
			return nil, fmt.Errorf("reach cluster: %w", err)
		}
		in.KubeVersion, in.APIVersions = kv, apis
	}
	manifest, err := render.Render(ctx, in)
	if err != nil {
		return nil, err
	}
	hash := apply.Hash(manifest)
	if r.RenderOnly {
		return &Result{Status: "rendered", Hash: hash, Manifest: manifest}, nil
	}
	if !r.Force {
		st, err := apply.LoadState(ctx, e.Kubeconfig, e.KubeCtx, r.Namespace, r.Release)
		if err != nil {
			return nil, err
		}
		if st != nil && st.Hash == hash {
			return &Result{Status: "unchanged", Hash: hash}, nil
		}
	}
	if r.CreateNamespace {
		if err := apply.EnsureNamespace(ctx, e.Kubeconfig, e.KubeCtx, r.Namespace); err != nil {
			return nil, fmt.Errorf("create namespace %s: %w", r.Namespace, err)
		}
	}
	objs, err := apply.Parse(manifest)
	if err != nil {
		return nil, err
	}
	prev, err := apply.LoadState(ctx, e.Kubeconfig, e.KubeCtx, r.Namespace, r.Release)
	if err != nil {
		return nil, err
	}
	done, err := apply.Apply(ctx, e.Kubeconfig, e.KubeCtx, r.Namespace, r.Release, objs)
	if err != nil {
		return &Result{Status: "failed", Hash: hash, Applied: names(done)}, err
	}
	res := &Result{Status: "applied", Hash: hash, Applied: names(done)}
	// Prune only after a fully successful apply, so a failed upgrade never deletes anything.
	if prev != nil {
		pruned, skipped, err := apply.Delete(ctx, e.Kubeconfig, e.KubeCtx, apply.Stale(prev.Inventory, done))
		res.Pruned, res.Skipped = names(pruned), names(skipped)
		if err != nil {
			return res, fmt.Errorf("prune: %w", err)
		}
	}
	if err := apply.SaveState(ctx, e.Kubeconfig, e.KubeCtx, r.Namespace, r.Release, apply.State{Hash: hash, Inventory: done}); err != nil {
		return res, err
	}
	return res, nil
}

// Uninstall removes every object a release applied, then its state.
// With dryRun it only reports what would be deleted. Namespaces and CRDs are
// never deleted. A release shirimiri does not know is an error, not a no-op.
func (e *Engine) Uninstall(ctx context.Context, release, namespace string, dryRun bool) (*Result, error) {
	if namespace == "" {
		namespace = "default"
	}
	st, err := apply.LoadState(ctx, e.Kubeconfig, e.KubeCtx, namespace, release)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("release %q not found in namespace %q", release, namespace)
	}
	if dryRun {
		res := &Result{Status: "dry-run"}
		for _, r := range st.Inventory {
			if r.Protected() {
				res.Skipped = append(res.Skipped, r.String())
			} else {
				res.Pruned = append(res.Pruned, r.String())
			}
		}
		return res, nil
	}
	deleted, skipped, err := apply.Delete(ctx, e.Kubeconfig, e.KubeCtx, st.Inventory)
	res := &Result{Status: "uninstalled", Pruned: names(deleted), Skipped: names(skipped)}
	if err != nil {
		res.Status = "failed"
		return res, err // keep the state so uninstall can be retried
	}
	if err := apply.DeleteState(ctx, e.Kubeconfig, e.KubeCtx, namespace, release); err != nil {
		return res, err
	}
	return res, nil
}

func names(refs []apply.Ref) []string {
	var out []string
	for _, r := range refs {
		out = append(out, r.String())
	}
	return out
}
