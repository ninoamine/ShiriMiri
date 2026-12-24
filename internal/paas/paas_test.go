package paas

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/ninoamine/shirimiri/internal/credbox"
	"github.com/ninoamine/shirimiri/internal/store"
)

const kubeconfig = `apiVersion: v1
kind: Config
current-context: docker-desktop
clusters:
- name: docker-desktop
  cluster:
    server: https://127.0.0.1:6443
users:
- name: docker-desktop
  user:
    token: sup3r-s3cret-token
contexts:
- name: docker-desktop
  context: {cluster: docker-desktop, user: docker-desktop}
`

func newSvc(withKey bool) (*Service, *store.Memory, *[]string) {
	db := store.NewMemory()
	var box *credbox.Box
	if withKey {
		box, _ = credbox.New("a-long-enough-passphrase")
	}
	var hosts []string
	s := New(db, box, nil)
	s.Check = func(_ context.Context, c *rest.Config) (string, error) {
		hosts = append(hosts, c.Host+"|"+c.BearerToken)
		return "Kubernetes v1.36.1", nil
	}
	return s, db, &hosts
}

func TestKubeconfigIsEncryptedAndChecked(t *testing.T) {
	s, db, hosts := newSvc(true)
	ctx := context.Background()
	err := s.Create(ctx, Input{Context: "dev", Name: "Staging", Method: MethodKubeconfig, Kubeconfig: kubeconfig})
	if err != nil {
		t.Fatal(err)
	}
	if (*hosts)[0] != "https://127.0.0.1:6443|sup3r-s3cret-token" {
		t.Fatalf("checked %v", *hosts)
	}
	p, _ := db.GetPaas(ctx, "dev", TypeKubernetes, "staging")
	if p.Status != StatusConnected || p.Message != "Kubernetes v1.36.1" || p.Type != TypeKubernetes {
		t.Fatalf("%+v", p)
	}
	if bytes.Contains(p.Secret, []byte("sup3r")) {
		t.Fatal("token stored in clear")
	}
	for _, v := range p.Config {
		if strings.Contains(v, "sup3r") {
			t.Fatal("secret leaked into config")
		}
	}
	cfg, err := s.Config(ctx, "dev", "staging")
	if err != nil || cfg.BearerToken != "sup3r-s3cret-token" {
		t.Fatalf("config roundtrip: %v %v", cfg, err)
	}
}

func TestSeveralClustersPerContext(t *testing.T) {
	s, db, _ := newSvc(true)
	ctx := context.Background()
	for _, n := range []string{"staging", "prod"} {
		if err := s.Create(ctx, Input{Context: "dev", Name: n, Method: MethodToken, Server: "https://k8s.example.com:6443", Token: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	if l, _ := db.ListPaas(ctx, "dev"); len(l) != 2 {
		t.Fatalf("%d clusters", len(l))
	}
	if err := s.Create(ctx, Input{Context: "dev", Name: "PROD", Method: MethodToken, Server: "https://k8s.example.com:6443", Token: "t"}); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
}

func TestServerOverrideForDockerDesktop(t *testing.T) {
	s, _, hosts := newSvc(true)
	err := s.Create(context.Background(), Input{Context: "dev", Name: "local", Method: MethodKubeconfig, Kubeconfig: kubeconfig,
		Server: "https://kubernetes.docker.internal:6443/"})
	if err != nil {
		t.Fatal(err)
	}
	if (*hosts)[0] != "https://kubernetes.docker.internal:6443|sup3r-s3cret-token" {
		t.Fatalf("checked %v", *hosts)
	}
}

func TestLoopbackFailureExplainsWhatToDo(t *testing.T) {
	s, db, _ := newSvc(true)
	s.Check = func(context.Context, *rest.Config) (string, error) {
		return "", errors.New("dial tcp 127.0.0.1:6443: connection refused")
	}
	if err := s.Create(context.Background(), Input{Context: "dev", Name: "local", Method: MethodKubeconfig, Kubeconfig: kubeconfig}); err != nil {
		t.Fatal(err)
	}
	p, _ := db.GetPaas(context.Background(), "dev", TypeKubernetes, "local")
	if p.Status != StatusUnreachable || !strings.Contains(p.Message, "kubernetes.docker.internal") || !strings.Contains(p.Message, "connection refused") {
		t.Fatalf("%+v", p)
	}
}

func TestUnsafeOrBadInputIsRefused(t *testing.T) {
	s, _, _ := newSvc(true)
	with := func(old, new string) string { return strings.Replace(kubeconfig, old, new, 1) }
	bad := map[string]Input{
		"bad name":     {Context: "dev", Name: "Bad_Name", Method: MethodToken, Server: "https://x", Token: "t"},
		"no method":    {Context: "dev", Name: "ok"},
		"not yaml":     {Context: "dev", Name: "ok", Method: MethodKubeconfig, Kubeconfig: "hello"},
		"exec plugin":  {Context: "dev", Name: "ok", Method: MethodKubeconfig, Kubeconfig: with("token: sup3r-s3cret-token", "exec: {apiVersion: client.authentication.k8s.io/v1, command: aws}")},
		"file ref":     {Context: "dev", Name: "ok", Method: MethodKubeconfig, Kubeconfig: with("server: https://127.0.0.1:6443", "server: https://127.0.0.1:6443\n    certificate-authority: /etc/ca.pem")},
		"token file":   {Context: "dev", Name: "ok", Method: MethodKubeconfig, Kubeconfig: with("token: sup3r-s3cret-token", "tokenFile: /var/run/token")},
		"insecure":     {Context: "dev", Name: "ok", Method: MethodKubeconfig, Kubeconfig: with("server: https://127.0.0.1:6443", "server: https://127.0.0.1:6443\n    insecure-skip-tls-verify: true")},
		"unknown ctx":  {Context: "dev", Name: "ok", Method: MethodKubeconfig, Kubeconfig: kubeconfig, KubeCtx: "nope"},
		"http server":  {Context: "dev", Name: "ok", Method: MethodToken, Server: "http://k8s:8080", Token: "t"},
		"creds in url": {Context: "dev", Name: "ok", Method: MethodToken, Server: "https://u:p@k8s", Token: "t"},
		"no token":     {Context: "dev", Name: "ok", Method: MethodToken, Server: "https://k8s"},
		"other type":   {Context: "dev", Name: "ok", Type: "s3", Method: MethodToken, Server: "https://k8s", Token: "t"},
		"bad override": {Context: "dev", Name: "ok", Method: MethodKubeconfig, Kubeconfig: kubeconfig, Server: "ftp://x"},
	}
	for name, in := range bad {
		if err := s.Create(context.Background(), in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestCredentialsNeedKey(t *testing.T) {
	s, _, _ := newSvc(false)
	err := s.Create(context.Background(), Input{Context: "dev", Name: "x", Method: MethodToken, Server: "https://k8s", Token: "t"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "SHIRIMIRI_SECRET_KEY") {
		t.Fatalf("got %v", err)
	}
}

func TestUpdateKeepsBlankSecretsAndDeleteForgets(t *testing.T) {
	s, db, hosts := newSvc(true)
	ctx := context.Background()
	if err := s.Create(ctx, Input{Context: "dev", Name: "c", Method: MethodToken, Server: "https://a.example.com", Token: "tok1", CA: "PEM1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(ctx, Input{Context: "dev", Name: "c", Server: "https://b.example.com"}); err != nil {
		t.Fatal(err)
	}
	if got := (*hosts)[1]; got != "https://b.example.com|tok1" {
		t.Fatalf("update checked %q", got)
	}
	if cfg, _ := s.Config(ctx, "dev", "c"); string(cfg.CAData) != "PEM1" {
		t.Fatal("blank CA must keep the stored one")
	}
	if err := s.Delete(ctx, "dev", TypeKubernetes, "c", false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetPaas(ctx, "dev", TypeKubernetes, "c"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("row should be gone")
	}
}

func TestIsLoopback(t *testing.T) {
	for u, want := range map[string]bool{"https://127.0.0.1:6443": true, "https://localhost:6443": true, "https://[::1]:6443": true,
		"https://kubernetes.docker.internal:6443": false, "https://10.0.0.5": false} {
		if IsLoopback(u) != want {
			t.Errorf("%s: want %v", u, want)
		}
	}
}

func TestCheckKubeAgainstAPIServer(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			http.Error(w, `{"kind":"Status","code":401,"message":"Unauthorized"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.1"}`))
	}))
	defer srv.Close()
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	db := store.NewMemory()
	box, _ := credbox.New("a-long-enough-passphrase")
	s := New(db, box, nil) // the real checker
	ctx := context.Background()
	if err := s.Create(ctx, Input{Context: "dev", Name: "ok", Method: MethodToken, Server: srv.URL, Token: "good", CA: ca}); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetPaas(ctx, "dev", TypeKubernetes, "ok"); p.Status != StatusConnected || p.Message != "Kubernetes v1.36.1" {
		t.Fatalf("%+v", p)
	}
	_ = s.Create(ctx, Input{Context: "dev", Name: "badtok", Method: MethodToken, Server: srv.URL, Token: "bad", CA: ca})
	if p, _ := db.GetPaas(ctx, "dev", TypeKubernetes, "badtok"); p.Status != StatusUnreachable {
		t.Fatalf("bad token: %+v", p)
	}
	_ = s.Create(ctx, Input{Context: "dev", Name: "noca", Method: MethodToken, Server: srv.URL, Token: "good"})
	if p, _ := db.GetPaas(ctx, "dev", TypeKubernetes, "noca"); p.Status != StatusUnreachable || !strings.Contains(p.Message, "certificate") {
		t.Fatalf("untrusted cert must fail with an explanation: %+v", p)
	}
}
