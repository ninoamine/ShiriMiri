package paas

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ninoamine/shirimiri/internal/credbox"
	"github.com/ninoamine/shirimiri/internal/engine"
	"github.com/ninoamine/shirimiri/internal/store"
)

type fakeInstaller struct {
	reqs      []engine.Request
	uninstall []string
	err       error
}

func (f *fakeInstaller) Install(_ context.Context, r engine.Request) (*engine.Result, error) {
	f.reqs = append(f.reqs, r)
	return &engine.Result{Status: "applied"}, f.err
}
func (f *fakeInstaller) Uninstall(_ context.Context, rel, ns string, _ bool) (*engine.Result, error) {
	f.uninstall = append(f.uninstall, ns+"/"+rel)
	return &engine.Result{}, f.err
}

func newSvc(t *testing.T, withKey bool) (*Service, *store.Memory, *fakeInstaller) {
	db := store.NewMemory()
	var box *credbox.Box
	if withKey {
		box, _ = credbox.New("a-long-enough-passphrase")
	}
	f := &fakeInstaller{}
	s := New(db, box, f)
	s.Sync = true
	s.Check = func(context.Context, string, string, string, string, bool) error { return nil }
	return s, db, f
}

func TestConnectEncryptsSecretAndChecks(t *testing.T) {
	s, db, _ := newSvc(t, true)
	var got string
	s.Check = func(_ context.Context, ep, _, ak, sk string, _ bool) error {
		got = ep + "|" + ak + "|" + sk
		return nil
	}
	err := s.Create(context.Background(), Input{Context: "dev", Name: "Store", Mode: Connect,
		Endpoint: "http://garage.local:3900/", Access: "GK1", Secret: "s3cr3t"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://garage.local:3900|GK1|s3cr3t" {
		t.Fatalf("check got %q", got)
	}
	p, _ := db.GetPaas(context.Background(), "dev", "store")
	if p.Status != StatusConnected || bytes.Contains(p.Secret, []byte("s3cr3t")) || len(p.Secret) == 0 {
		t.Fatalf("bad row: %+v", p)
	}
	for _, v := range p.Config {
		if strings.Contains(v, "s3cr3t") {
			t.Fatal("secret leaked into config")
		}
	}
}

func TestConnectUnreachableIsKeptWithStatus(t *testing.T) {
	s, db, _ := newSvc(t, true)
	s.Check = func(context.Context, string, string, string, string, bool) error {
		return errors.New("dial tcp: refused")
	}
	if err := s.Create(context.Background(), Input{Context: "dev", Name: "x", Mode: Connect, Endpoint: "https://s3.example.com", Access: "a", Secret: "b"}); err != nil {
		t.Fatal(err)
	}
	p, _ := db.GetPaas(context.Background(), "dev", "x")
	if p.Status != StatusUnreachable || !strings.Contains(p.Message, "refused") {
		t.Fatalf("%+v", p)
	}
}

func TestCredentialsNeedKey(t *testing.T) {
	s, _, _ := newSvc(t, false)
	err := s.Create(context.Background(), Input{Context: "dev", Name: "x", Mode: Connect, Endpoint: "https://s3.example.com", Access: "a", Secret: "b"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "SHIRIMIRI_SECRET_KEY") {
		t.Fatalf("got %v", err)
	}
}

func TestValidation(t *testing.T) {
	s, _, _ := newSvc(t, true)
	bad := []Input{
		{Context: "dev", Name: "Bad_Name", Mode: Connect},
		{Context: "dev", Name: "ok", Mode: "weird"},
		{Context: "dev", Name: "ok", Mode: Connect, Endpoint: "ftp://x", Access: "a", Secret: "b"},
		{Context: "dev", Name: "ok", Mode: Connect, Endpoint: "https://u:p@x", Access: "a", Secret: "b"},
		{Context: "dev", Name: "ok", Mode: Connect, Endpoint: "https://x", Secret: "b"},
		{Context: "dev", Name: "ok", Mode: Install, SourceKind: "oci", SourceURL: "git+https://x"},
		{Context: "dev", Name: "ok", Mode: Install, SourceKind: "oci", SourceURL: "oci://r/c", CredUser: "u"},
		{Context: "dev", Name: "ok", Mode: Install, SourceKind: "oci", SourceURL: "oci://git.deuxfleurs.fr/deuxfleurs/charts/garage"},
		{Context: "bad-", Name: "ok", Mode: Install, SourceKind: "git", SourceURL: "git+https://x/y.git"},
	}
	for i, in := range bad {
		if err := s.Create(context.Background(), in); !errors.Is(err, ErrInvalid) {
			t.Errorf("case %d: got %v", i, err)
		}
	}
}

func TestInstallAndDelete(t *testing.T) {
	s, db, f := newSvc(t, true)
	ctx := context.Background()
	in := Input{Context: "Dev", Name: "garage", Mode: Install, SourceKind: "git", SourceURL: DefaultGarageChart, CredSecret: "tok"}
	if err := s.Create(ctx, in); err != nil {
		t.Fatal(err)
	}
	r := f.reqs[0]
	if r.Namespace != "shirimiri-dev" || r.Release != "garage-garage" || !r.CreateNamespace || r.Auth == nil ||
		r.Auth.GitToken != "tok" || r.Auth.GitHost != "git.deuxfleurs.fr" {
		t.Fatalf("request: %+v auth=%+v", r, r.Auth)
	}
	if p, _ := db.GetPaas(ctx, "dev", "garage"); p.Status != StatusInstalled {
		t.Fatalf("status %s", p.Status)
	}
	if err := s.Create(ctx, in); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	// Edit keeps the stored token when the field is blank, and reinstalls.
	in.CredSecret = ""
	in.SourceURL += "&x=1"
	if err := s.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	if r := f.reqs[1]; r.Auth.GitToken != "tok" || !r.Force {
		t.Fatalf("update request: %+v", r)
	}
	if err := s.Delete(ctx, "dev", "garage", false); err != nil {
		t.Fatal(err)
	}
	if len(f.uninstall) != 1 || f.uninstall[0] != "shirimiri-dev/garage-garage" {
		t.Fatalf("uninstall %v", f.uninstall)
	}
	if _, err := db.GetPaas(ctx, "dev", "garage"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("row should be gone")
	}
}

func TestInstallFailureAndFailedUninstallKeepRow(t *testing.T) {
	s, db, f := newSvc(t, true)
	ctx := context.Background()
	f.err = errors.New("boom")
	if err := s.Create(ctx, Input{Context: "dev", Name: "g", Mode: Install, SourceKind: "oci", SourceURL: "oci://r/c:1.0.0"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetPaas(ctx, "dev", "g"); p.Status != StatusFailed || p.Message != "boom" {
		t.Fatalf("%+v", p)
	}
	if err := s.Delete(ctx, "dev", "g", false); err == nil {
		t.Fatal("failed uninstall must be reported")
	}
	if _, err := db.GetPaas(ctx, "dev", "g"); err != nil {
		t.Fatal("row must stay so the delete can be retried")
	}
	if err := s.Delete(ctx, "dev", "g", true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetPaas(ctx, "dev", "g"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("forced delete must remove the row")
	}
	f.err = nil
	if err := s.Create(ctx, Input{Context: "dev", Name: "g", Mode: Install, SourceKind: "oci", SourceURL: "oci://r/c:1.0.0"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "dev", "g", false); err != nil {
		t.Fatal(err)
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
