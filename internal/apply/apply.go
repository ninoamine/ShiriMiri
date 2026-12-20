// Package apply sends rendered manifests to a cluster with server-side apply.
package apply

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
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
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: kubeContext})
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, err
	}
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
