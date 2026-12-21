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
}

// Result describes what happened.
type Result struct {
	Status   string   `json:"status"` // rendered | applied | unchanged
	Hash     string   `json:"hash"`
	Applied  []string `json:"applied,omitempty"`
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
	so := source.Options{Cache: e.Cache, Version: r.Version, Refresh: r.Refresh,
		S3Endpoint: e.S3Endpoint, S3Insecure: e.S3Insecure, Auth: source.AuthFromEnv(), Logf: e.Logf}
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
		same, err := apply.Unchanged(ctx, e.Kubeconfig, e.KubeCtx, r.Namespace, r.Release, hash)
		if err != nil {
			return nil, err
		}
		if same {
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
	done, err := apply.Apply(ctx, e.Kubeconfig, e.KubeCtx, r.Namespace, r.Release, objs)
	if err != nil {
		return &Result{Status: "failed", Hash: hash, Applied: done}, err
	}
	if err := apply.SaveHash(ctx, e.Kubeconfig, e.KubeCtx, r.Namespace, r.Release, hash); err != nil {
		return nil, err
	}
	return &Result{Status: "applied", Hash: hash, Applied: done}, nil
}
