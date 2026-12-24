package paas

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/ninoamine/shirimiri/internal/apply"
	"github.com/ninoamine/shirimiri/internal/credbox"
	"github.com/ninoamine/shirimiri/internal/engine"
	"github.com/ninoamine/shirimiri/internal/store"
)

type fakeInstaller struct {
	reqs      []engine.Request
	uninstall []string
	err       error
	uninstCfg []*rest.Config
	onInstall func(engine.Request)
}

func (f *fakeInstaller) Install(_ context.Context, r engine.Request) (*engine.Result, error) {
	f.reqs = append(f.reqs, r)
	if f.onInstall != nil {
		f.onInstall(r)
	}
	return &engine.Result{Status: "applied"}, f.err
}

func (f *fakeInstaller) Uninstall(ctx context.Context, rel, ns string, _ bool) (*engine.Result, error) {
	f.uninstall = append(f.uninstall, ns+"/"+rel)
	f.uninstCfg = append(f.uninstCfg, apply.ConfigFrom(ctx))
	return &engine.Result{}, f.err
}

func newS3Svc(t *testing.T) (*Service, *store.Memory, *fakeInstaller) {
	db := store.NewMemory()
	box, _ := credbox.New("a-long-enough-passphrase")
	f := &fakeInstaller{}
	s := New(db, box, f)
	s.Sync = true
	s.Check = func(context.Context, *rest.Config) (string, error) { return "Kubernetes v1.36.1", nil }
	s.CheckS3 = func(context.Context, string, string, string, string, bool) error { return nil }
	return s, db, f
}

func addCluster(t *testing.T, s *Service, name string) {
	t.Helper()
	if err := s.Create(context.Background(), Input{Context: "dev", Name: name, Type: TypeKubernetes, Method: MethodToken,
		Server: "https://" + name + ".example.com:6443", Token: "tok-" + name}); err != nil {
		t.Fatal(err)
	}
}

func TestS3ConnectEncryptsSecretAndChecks(t *testing.T) {
	s, db, _ := newS3Svc(t)
	var got string
	s.CheckS3 = func(_ context.Context, ep, _, ak, sk string, _ bool) error {
		got = ep + "|" + ak + "|" + sk
		return nil
	}
	err := s.Create(context.Background(), Input{Context: "dev", Name: "Store", Type: TypeS3, Mode: Connect,
		Endpoint: "http://garage.local:3900/", Access: "GK1", SecretKey: "s3cr3t"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://garage.local:3900|GK1|s3cr3t" {
		t.Fatalf("check got %q", got)
	}
	p, _ := db.GetPaas(context.Background(), "dev", TypeS3, "store")
	if p.Status != StatusConnected || bytes.Contains(p.Secret, []byte("s3cr3t")) || len(p.Secret) == 0 {
		t.Fatalf("bad row: %+v", p)
	}
	for _, v := range p.Config {
		if strings.Contains(v, "s3cr3t") {
			t.Fatal("secret leaked into config")
		}
	}
}

func TestS3ConnectUnreachableIsKept(t *testing.T) {
	s, db, _ := newS3Svc(t)
	s.CheckS3 = func(context.Context, string, string, string, string, bool) error {
		return errors.New("dial tcp: refused")
	}
	if err := s.Create(context.Background(), Input{Context: "dev", Name: "x", Type: TypeS3, Mode: Connect, Endpoint: "https://s3.example.com", Access: "a", SecretKey: "b"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetPaas(context.Background(), "dev", TypeS3, "x"); p.Status != StatusUnreachable || !strings.Contains(p.Message, "refused") {
		t.Fatalf("%+v", p)
	}
}

func TestS3InstallNeedsAClusterOfTheContext(t *testing.T) {
	s, db, f := newS3Svc(t)
	ctx := context.Background()
	in := Input{Context: "dev", Name: "garage", Type: TypeS3, Mode: Install, SourceKind: "git", SourceURL: DefaultGarageChart}
	if err := s.Create(ctx, in); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "add one first") {
		t.Fatalf("no cluster: %v", err)
	}
	in.Cluster = "nope"
	if err := s.Create(ctx, in); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown cluster: %v", err)
	}
	// Another context's cluster, or a non-cluster PaaS, is no good either.
	if err := s.Create(ctx, Input{Context: "prod", Name: "k", Type: TypeKubernetes, Method: MethodToken, Server: "https://k.example.com", Token: "t"}); err != nil {
		t.Fatal(err)
	}
	in.Cluster = "k"
	if err := s.Create(ctx, in); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cluster of another context: %v", err)
	}
	if len(f.reqs) != 0 {
		t.Fatal("nothing must be installed")
	}
	_ = db
}

func TestS3InstallUsesTheChosenClustersConnection(t *testing.T) {
	s, db, f := newS3Svc(t)
	ctx := context.Background()
	addCluster(t, s, "staging")
	addCluster(t, s, "prod")
	in := Input{Context: "Dev", Name: "garage", Type: TypeS3, Mode: Install, Cluster: "prod", SourceKind: "git", SourceURL: DefaultGarageChart, CredSecret: "tok"}
	if err := s.Create(ctx, in); err != nil {
		t.Fatal(err)
	}
	r := f.reqs[0]
	if r.Cluster == nil || r.Cluster.Host != "https://prod.example.com:6443" || r.Cluster.BearerToken != "tok-prod" {
		t.Fatalf("installed on the wrong cluster: %+v", r.Cluster)
	}
	if r.Namespace != "shirimiri-dev" || r.Release != "garage-garage" || !r.CreateNamespace || r.Auth == nil ||
		r.Auth.GitToken != "tok" || r.Auth.GitHost != "git.deuxfleurs.fr" {
		t.Fatalf("request: %+v auth=%+v", r, r.Auth)
	}
	if p, _ := db.GetPaas(ctx, "dev", TypeS3, "garage"); p.Status != StatusInstalled || p.Config["cluster"] != "prod" {
		t.Fatalf("%+v", p)
	}
	if err := s.Create(ctx, in); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	// Editing keeps the stored token and the cluster, and installs again.
	in.CredSecret, in.Cluster, in.SourceURL = "", "staging", in.SourceURL+"&x=1"
	if err := s.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	if r := f.reqs[1]; r.Auth.GitToken != "tok" || !r.Force || r.Cluster.Host != "https://prod.example.com:6443" {
		t.Fatalf("update request: %+v", r)
	}

	// The cluster cannot be deleted while the service is installed on it.
	if err := s.Delete(ctx, "dev", TypeKubernetes, "prod", false); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "garage") {
		t.Fatalf("cluster delete: %v", err)
	}
	if err := s.Delete(ctx, "dev", TypeKubernetes, "staging", false); err != nil {
		t.Fatalf("an unused cluster can go: %v", err)
	}
	// Uninstall goes through the same cluster.
	if err := s.Delete(ctx, "dev", TypeS3, "garage", false); err != nil {
		t.Fatal(err)
	}
	if len(f.uninstall) != 1 || f.uninstall[0] != "shirimiri-dev/garage-garage" || f.uninstCfg[0] == nil || f.uninstCfg[0].Host != "https://prod.example.com:6443" {
		t.Fatalf("uninstall %v %+v", f.uninstall, f.uninstCfg)
	}
	if err := s.Delete(ctx, "dev", TypeKubernetes, "prod", false); err != nil {
		t.Fatalf("cluster is free now: %v", err)
	}
}

func TestS3InstallFailureAndForcedDelete(t *testing.T) {
	s, db, f := newS3Svc(t)
	ctx := context.Background()
	addCluster(t, s, "k")
	f.err = errors.New("boom")
	in := Input{Context: "dev", Name: "g", Type: TypeS3, Mode: Install, Cluster: "k", SourceKind: "oci", SourceURL: "oci://r/c"}
	if err := s.Create(ctx, in); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetPaas(ctx, "dev", TypeS3, "g"); p.Status != StatusFailed || p.Message != "boom" {
		t.Fatalf("%+v", p)
	}
	if err := s.Delete(ctx, "dev", TypeS3, "g", false); err == nil {
		t.Fatal("failed uninstall must be reported")
	}
	if _, err := db.GetPaas(ctx, "dev", TypeS3, "g"); err != nil {
		t.Fatal("row must stay so the delete can be retried")
	}
	if err := s.Delete(ctx, "dev", TypeS3, "g", true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetPaas(ctx, "dev", TypeS3, "g"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("forced delete must remove the row")
	}
}

func TestS3Validation(t *testing.T) {
	s, _, _ := newS3Svc(t)
	addCluster(t, s, "k")
	bad := []Input{
		{Context: "dev", Name: "Bad_Name", Type: TypeS3, Mode: Connect},
		{Context: "dev", Name: "ok", Type: TypeS3, Mode: "weird"},
		{Context: "dev", Name: "ok", Type: TypeS3, Mode: Connect, Endpoint: "ftp://x", Access: "a", SecretKey: "b"},
		{Context: "dev", Name: "ok", Type: TypeS3, Mode: Connect, Endpoint: "https://u:p@x", Access: "a", SecretKey: "b"},
		{Context: "dev", Name: "ok", Type: TypeS3, Mode: Connect, Endpoint: "https://x", SecretKey: "b"},
		{Context: "dev", Name: "ok", Type: TypeS3, Mode: Install, Cluster: "k", SourceKind: "oci", SourceURL: "git+https://x"},
		{Context: "dev", Name: "ok", Type: TypeS3, Mode: Install, Cluster: "k", SourceKind: "oci", SourceURL: "oci://r/c", CredUser: "u"},
		{Context: "bad-", Name: "ok", Type: TypeS3, Mode: Install, Cluster: "k", SourceKind: "git", SourceURL: "git+https://x/y.git"},
		{Context: "dev", Name: "ok", Type: "mongodb"},
	}
	for i, in := range bad {
		if err := s.Create(context.Background(), in); !errors.Is(err, ErrInvalid) {
			t.Errorf("case %d: got %v", i, err)
		}
	}
}

func TestNamespace(t *testing.T) {
	if _, err := Namespace(strings.Repeat("a", 60)); err == nil {
		t.Fatal("too long")
	}
	if ns, err := Namespace("Prod"); err != nil || ns != "shirimiri-prod" {
		t.Fatalf("%q %v", ns, err)
	}
}
