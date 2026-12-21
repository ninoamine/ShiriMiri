package apply

import "testing"

func TestStaleAndProtected(t *testing.T) {
	cm := Ref{Version: "v1", Kind: "ConfigMap", Namespace: "ns", Name: "a"}
	dep := Ref{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "ns", Name: "web"}
	crd := Ref{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition", Name: "x.example.com"}
	got := Stale([]Ref{cm, dep, crd}, []Ref{dep})
	if len(got) != 2 || got[0] != cm || got[1] != crd {
		t.Fatalf("unexpected stale set: %v", got)
	}
	if cm.Protected() || !crd.Protected() || !(Ref{Kind: "Namespace", Name: "n"}).Protected() {
		t.Fatal("only Namespaces and CRDs are protected")
	}
	if dep.String() != "Deployment/web (ns)" {
		t.Fatal(dep.String())
	}
}
