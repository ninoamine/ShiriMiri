// Package apply sends rendered manifests to a cluster with server-side apply.
package apply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sort"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
)

const fieldManager = "shirimiri"

// Parse splits a multi-document manifest into objects, skipping empty docs.
func Parse(manifest string) ([]*unstructured.Unstructured, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(manifest)), 4096)
	var out []*unstructured.Unstructured
	for {
		obj := map[string]any{}
		if err := dec.Decode(&obj); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if len(obj) == 0 {
			continue
		}
		out = append(out, &unstructured.Unstructured{Object: obj})
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i].GetKind()) < rank(out[j].GetKind()) })
	return out, nil
}

// rank orders kinds so that namespaces and CRDs exist before what uses them.
func rank(kind string) int {
	switch kind {
	case "Namespace":
		return 0
	case "CustomResourceDefinition":
		return 1
	default:
		return 2
	}
}

// Apply server-side applies every object into the cluster of the given
// kubeconfig context ("" = current). Returns "kind/name" for each applied object.
func Apply(ctx context.Context, kubeconfig, kubeContext, namespace, release string, objs []*unstructured.Unstructured) ([]string, error) {
	cfg, err := restConfig(kubeconfig, kubeContext)
	if err != nil {
		return nil, err
	}
	return applyWith(ctx, cfg, namespace, release, objs)
}

func restConfig(kubeconfig, kubeContext string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: kubeContext})
	return cc.ClientConfig()
}

func applyWith(ctx context.Context, cfg *rest.Config, namespace, release string, objs []*unstructured.Unstructured) ([]string, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	groups, err := restmapper.GetAPIGroupResources(dc)
	if err != nil {
		return nil, err
	}
	mapper := restmapper.NewDiscoveryRESTMapper(groups)

	var done []string
	for _, o := range objs {
		gvk := o.GroupVersionKind()
		m, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			// A CRD applied earlier in this run may not be in the cached mapping yet.
			groups, _ = restmapper.GetAPIGroupResources(dc)
			mapper = restmapper.NewDiscoveryRESTMapper(groups)
			if m, err = mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
				return done, fmt.Errorf("%s %s: %w", gvk.Kind, o.GetName(), err)
			}
		}
		labels := o.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels["shirimiri.io/release"] = release
		o.SetLabels(labels)

		var ri dynamic.ResourceInterface
		if m.Scope.Name() == meta.RESTScopeNameNamespace {
			ns := o.GetNamespace()
			if ns == "" {
				ns = namespace
				o.SetNamespace(ns)
			}
			ri = dyn.Resource(m.Resource).Namespace(ns)
		} else {
			ri = dyn.Resource(m.Resource)
		}
		data, err := o.MarshalJSON()
		if err != nil {
			return done, err
		}
		force := true
		if _, err := ri.Patch(ctx, o.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: fieldManager, Force: &force}); err != nil {
			return done, fmt.Errorf("apply %s/%s: %w", gvk.Kind, o.GetName(), err)
		}
		done = append(done, gvk.Kind+"/"+o.GetName())
	}
	return done, nil
}

var cmGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// Hash returns the digest of a rendered manifest.
func Hash(manifest string) string {
	sum := sha256.Sum256([]byte(manifest))
	return hex.EncodeToString(sum[:])
}

func stateName(release string) string { return "shirimiri-release-" + release }

// Unchanged reports whether the release was last applied with exactly this
// manifest hash. A missing state (first install, deleted ConfigMap) is "changed".
func Unchanged(ctx context.Context, kubeconfig, kubeContext, namespace, release, hash string) (bool, error) {
	cfg, err := restConfig(kubeconfig, kubeContext)
	if err != nil {
		return false, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return false, err
	}
	cm, err := dyn.Resource(cmGVR).Namespace(namespace).Get(ctx, stateName(release), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	got, _, _ := unstructured.NestedString(cm.Object, "data", "manifestHash")
	return got == hash, nil
}

// SaveHash records the hash of the manifest that was just applied.
func SaveHash(ctx context.Context, kubeconfig, kubeContext, namespace, release, hash string) error {
	cfg, err := restConfig(kubeconfig, kubeContext)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	cm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": stateName(release), "namespace": namespace,
			"labels": map[string]any{"shirimiri.io/release": release}},
		"data": map[string]any{"manifestHash": hash},
	}}
	data, err := cm.MarshalJSON()
	if err != nil {
		return err
	}
	force := true
	_, err = dyn.Resource(cmGVR).Namespace(namespace).Patch(ctx, stateName(release), types.ApplyPatchType, data,
		metav1.PatchOptions{FieldManager: fieldManager, Force: &force})
	return err
}

// EnsureNamespace creates the namespace if it does not exist (server-side apply, idempotent).
func EnsureNamespace(ctx context.Context, kubeconfig, kubeContext, namespace string) error {
	cfg, err := restConfig(kubeconfig, kubeContext)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ns := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": namespace}}}
	data, err := ns.MarshalJSON()
	if err != nil {
		return err
	}
	force := true
	_, err = dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}).
		Patch(ctx, namespace, types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: fieldManager, Force: &force})
	return err
}

// Capabilities asks the cluster for its version and served API versions so
// charts render for the cluster they will be applied to.
func Capabilities(ctx context.Context, kubeconfig, kubeContext string) (string, []string, error) {
	cfg, err := restConfig(kubeconfig, kubeContext)
	if err != nil {
		return "", nil, err
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return "", nil, err
	}
	v, err := dc.ServerVersion()
	if err != nil {
		return "", nil, err
	}
	_, lists, _ := dc.ServerGroupsAndResources() // partial results are fine
	var apis []string
	for _, l := range lists {
		apis = append(apis, l.GroupVersion)
		for _, r := range l.APIResources {
			apis = append(apis, l.GroupVersion+"/"+r.Kind)
		}
	}
	return v.GitVersion, apis, nil
}
