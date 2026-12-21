// Package render turns a chart plus values into Kubernetes manifests
// using the Helm SDK, client-side only (no cluster access needed).
package render

import (
	"context"
	"fmt"
	"os"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/strvals"
	"sigs.k8s.io/yaml"
)

// Input describes one render.
type Input struct {
	ChartPath   string // directory or .tgz
	ReleaseName string
	Namespace   string
	ValueFiles  []string // local files, merged in order (later wins)
	Set         []string // key=val overrides, applied last
	KubeVersion string   // e.g. 1.31.0; empty means DefaultKubeVersion
	APIVersions []string // cluster API versions for .Capabilities; may be empty
}

// DefaultKubeVersion is assumed when rendering without a cluster. Helm's own
// default (1.20) is too old for most current charts' kubeVersion constraints.
const DefaultKubeVersion = "1.31.0"

// Render returns the multi-document YAML manifest.
func Render(ctx context.Context, in Input) (string, error) {
	ch, err := loader.Load(in.ChartPath)
	if err != nil {
		return "", fmt.Errorf("load chart: %w", err)
	}
	if deps := ch.Metadata.Dependencies; len(deps) > len(ch.Dependencies()) {
		return "", fmt.Errorf("chart has %d declared dependencies but only %d are vendored in charts/; run `helm dependency build` first", len(deps), len(ch.Dependencies()))
	}
	vals := map[string]any{}
	for _, f := range in.ValueFiles {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		m := map[string]any{}
		if err := yaml.Unmarshal(b, &m); err != nil {
			return "", fmt.Errorf("values %s: %w", f, err)
		}
		vals = merge(vals, m)
	}
	for _, s := range in.Set {
		if err := strvals.ParseInto(s, vals); err != nil {
			return "", fmt.Errorf("--set %q: %w", s, err)
		}
	}
	inst := action.NewInstall(&action.Configuration{})
	inst.DryRun, inst.ClientOnly, inst.Replace = true, true, true
	kv := in.KubeVersion
	if kv == "" {
		kv = DefaultKubeVersion
	}
	if inst.KubeVersion, err = chartutil.ParseKubeVersion(kv); err != nil {
		return "", fmt.Errorf("kube version %q: %w", kv, err)
	}
	inst.APIVersions = chartutil.VersionSet(in.APIVersions)
	inst.ReleaseName, inst.Namespace = in.ReleaseName, in.Namespace
	rel, err := inst.RunWithContext(ctx, ch, vals)
	if err != nil {
		return "", fmt.Errorf("render: %w", err)
	}
	return rel.Manifest, nil
}

func merge(dst, src map[string]any) map[string]any {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				dst[k] = merge(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
	return dst
}
