package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/ninoamine/shirimiri/internal/contexts"
	"github.com/ninoamine/shirimiri/internal/credbox"
	"github.com/ninoamine/shirimiri/internal/engine"
	"github.com/ninoamine/shirimiri/internal/kv"
	"github.com/ninoamine/shirimiri/internal/paas"
	"github.com/ninoamine/shirimiri/internal/store"
)

type client struct {
	t       *testing.T
	h       http.Handler
	cookies []*http.Cookie
}

func (c *client) do(method, path string, form url.Values, hdr ...string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(method, path, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	for _, ck := range c.cookies {
		r.AddCookie(ck)
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	for _, ck := range w.Result().Cookies() {
		if ck.MaxAge < 0 {
			c.cookies = nil
		} else {
			c.cookies = append(c.cookies, ck)
		}
	}
	return w
}

func newClient(t *testing.T) (*client, *store.Memory, *kv.Memory) {
	db, k := store.NewMemory(), kv.NewMemory()
	return &client{t: t, h: New(db, contexts.New(db, k), paas.New(db, nil, nil)).Handler()}, db, k
}

func loc(w *httptest.ResponseRecorder) string { return w.Header().Get("Location") }

func TestFirstRunSetupThenLogin(t *testing.T) {
	c, _, _ := newClient(t)
	if w := c.do("GET", "/settings/contexts", nil); w.Code != 303 || loc(w) != "/setup" {
		t.Fatalf("before setup: %d %s", w.Code, loc(w))
	}
	if w := c.do("POST", "/setup", url.Values{"username": {"amine"}, "password": {"short"}, "confirm": {"short"}}); w.Code != 422 {
		t.Errorf("short password: %d", w.Code)
	}
	if w := c.do("POST", "/setup", url.Values{"username": {"amine"}, "password": {"long-enough-pass"}, "confirm": {"different-pass-1"}}); w.Code != 422 {
		t.Errorf("mismatch: %d", w.Code)
	}
	if w := c.do("POST", "/setup", url.Values{"username": {"amine"}, "password": {"long-enough-pass"}, "confirm": {"long-enough-pass"}}); w.Code != 303 || loc(w) != "/settings/contexts" {
		t.Fatalf("setup: %d %s", w.Code, loc(w))
	}
	if w := c.do("GET", "/settings/contexts", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "default") {
		t.Fatalf("contexts after setup: %d", w.Code)
	}
	// setup is closed once a user exists
	if w := c.do("GET", "/setup", nil); loc(w) != "/login" {
		t.Errorf("setup stays open: %d %s", w.Code, loc(w))
	}
	c.do("POST", "/logout", nil)
	if w := c.do("GET", "/settings/contexts", nil); loc(w) != "/login" {
		t.Errorf("logged out but page served: %d", w.Code)
	}
	if w := c.do("POST", "/login", url.Values{"username": {"amine"}, "password": {"nope"}}); w.Code != 401 {
		t.Errorf("bad password: %d", w.Code)
	}
	if w := c.do("POST", "/login", url.Values{"username": {"ghost"}, "password": {"nope"}}); w.Code != 401 {
		t.Errorf("unknown user: %d", w.Code)
	}
	if w := c.do("POST", "/login", url.Values{"username": {"AMINE"}, "password": {"long-enough-pass"}}); w.Code != 303 {
		t.Errorf("good login: %d", w.Code)
	}
}

func loggedIn(t *testing.T) (*client, *store.Memory, *kv.Memory) {
	c, db, k := newClient(t)
	c.do("POST", "/setup", url.Values{"username": {"a"}, "password": {"long-enough-pass"}, "confirm": {"long-enough-pass"}})
	return c, db, k
}

func TestContextLifecycle(t *testing.T) {
	c, _, _ := loggedIn(t)
	create := func(name string) *httptest.ResponseRecorder {
		return c.do("POST", "/settings/contexts", url.Values{"name": {name}, "description": {"d"}, "color": {"#aabbcc"}, "labels": {"tier=prod"}})
	}
	if w := create("production"); w.Code != 303 || loc(w) != "/c/production?msg=Context+created." {
		t.Fatalf("create: %d %s", w.Code, loc(w))
	}
	if w := create("Production"); w.Code != 409 {
		t.Errorf("duplicate: %d", w.Code)
	}
	if w := create("bad name"); w.Code != 422 {
		t.Errorf("invalid name: %d", w.Code)
	}
	w := c.do("GET", "/c/production", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "tier=prod") {
		t.Errorf("detail: %d", w.Code)
	}
	if w := c.do("POST", "/c/production", url.Values{"description": {"live"}, "color": {"#112233"}, "labels": {""}}); w.Code != 303 {
		t.Errorf("update: %d", w.Code)
	}
	if b := c.do("GET", "/c/production", nil).Body.String(); !strings.Contains(b, "live") || strings.Contains(b, "tier=prod") {
		t.Error("update not shown")
	}
	if w := c.do("POST", "/c/default/delete", nil); !strings.Contains(loc(w), "err=") {
		t.Errorf("default delete allowed: %s", loc(w))
	}
	if w := c.do("POST", "/c/production/delete", nil); loc(w) != "/settings/contexts?msg=Context+deleted." {
		t.Errorf("delete: %s", loc(w))
	}
	if w := c.do("GET", "/c/production", nil); w.Code != 303 {
		t.Errorf("deleted context still served: %d", w.Code)
	}
}

func TestEscapesUserText(t *testing.T) {
	c, _, _ := loggedIn(t)
	c.do("POST", "/settings/contexts", url.Values{"name": {"x"}, "description": {"<script>alert(1)</script>"}})
	if b := c.do("GET", "/settings/contexts", nil).Body.String(); strings.Contains(b, "<script>alert") {
		t.Error("description not escaped")
	}
}

func TestCrossSiteRefused(t *testing.T) {
	c, _, _ := loggedIn(t)
	w := c.do("POST", "/settings/contexts", url.Values{"name": {"evil"}}, "Origin", "https://evil.example")
	if w.Code != 403 {
		t.Errorf("foreign Origin: %d", w.Code)
	}
	w = c.do("POST", "/settings/contexts", url.Values{"name": {"evil"}}, "Sec-Fetch-Site", "cross-site")
	if w.Code != 403 {
		t.Errorf("cross-site fetch: %d", w.Code)
	}
}

func TestSettingsAndRefresh(t *testing.T) {
	c, db, k := loggedIn(t)
	if w := c.do("POST", "/settings/general", url.Values{"ttl": {"1"}}); w.Code != 422 {
		t.Errorf("1s accepted: %d", w.Code)
	}
	if w := c.do("POST", "/settings/general", url.Values{"ttl": {"abc"}}); w.Code != 422 {
		t.Errorf("non-number accepted: %d", w.Code)
	}
	if w := c.do("POST", "/settings/general", url.Values{"ttl": {"600"}}); w.Code != 303 {
		t.Errorf("save: %d", w.Code)
	}
	if v, _, _ := db.GetSetting(nil, contexts.SettingTTL); v != "600" {
		t.Errorf("persisted %q", v)
	}
	c.do("GET", "/settings/contexts", nil)
	if k.Len() == 0 {
		t.Fatal("nothing cached")
	}
	if w := c.do("POST", "/cache/refresh", url.Values{"next": {"//evil.example"}}); loc(w) != "/settings/contexts?msg=Cache+refreshed." {
		t.Errorf("open redirect or failure: %s", loc(w))
	}
	if k.Len() != 0 {
		t.Error("refresh kept keys")
	}
	k.Down = true
	if w := c.do("POST", "/cache/refresh", url.Values{"next": {"/settings/general"}}); !strings.Contains(loc(w), "err=") {
		t.Errorf("down refresh should report error: %s", loc(w))
	}
	if w := c.do("GET", "/settings/contexts", nil); w.Code != 200 {
		t.Errorf("UI broke with Valkey down: %d", w.Code)
	}
}

func TestPaasPagesAndContextDeleteGuard(t *testing.T) {
	db, k := store.NewMemory(), kv.NewMemory()
	box, _ := credbox.New("a-long-enough-passphrase")
	ps := paas.New(db, box, nil)
	ps.Check = func(context.Context, *rest.Config) (string, error) { return "Kubernetes v1.36.1", nil }
	c := &client{t: t, h: New(db, contexts.New(db, k), ps).Handler()}
	c.do("POST", "/setup", url.Values{"username": {"admin"}, "password": {"correct horse battery"}, "confirm": {"correct horse battery"}})
	c.do("POST", "/settings/contexts", url.Values{"name": {"dev"}, "color": {"#112233"}})

	w := c.do("GET", "/c/dev/paas/kubernetes", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "No Kubernetes PaaS in this context yet") || !strings.Contains(w.Body.String(), `href="/c/dev/paas/kubernetes"`) {
		t.Fatalf("empty list: %d %s", w.Code, w.Body.String())
	}
	// A refused form re-opens the dialog with the error and never echoes the token.
	w = c.do("POST", "/c/dev/paas/kubernetes", url.Values{"name": {"k"}, "method": {"token"}, "server_token": {"http://insecure"}, "token": {"tok-secret"}})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "https URL") || !strings.Contains(w.Body.String(), `<dialog id="add" open>`) || strings.Contains(w.Body.String(), "tok-secret") {
		t.Fatalf("refused: %d", w.Code)
	}
	w = c.do("POST", "/c/dev/paas/kubernetes", url.Values{"name": {"staging"}, "method": {"token"}, "server_token": {"https://k8s.example.com:6443"}, "token": {"tok-secret"}})
	if w.Code != 303 {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	w = c.do("GET", "/c/dev/paas/kubernetes", nil)
	if !strings.Contains(w.Body.String(), "https://k8s.example.com:6443") || !strings.Contains(w.Body.String(), "Kubernetes v1.36.1") || strings.Contains(w.Body.String(), "tok-secret") {
		t.Fatalf("list: %s", w.Body.String())
	}
	if w = c.do("GET", "/c/dev/paas/kubernetes/staging", nil); w.Code != 200 || strings.Contains(w.Body.String(), "tok-secret") {
		t.Fatalf("edit page: %d", w.Code)
	}
	if w = c.do("POST", "/c/dev/paas/kubernetes/staging", url.Values{"server": {"https://k8s2.example.com:6443"}}); w.Code != 303 {
		t.Fatalf("update: %d", w.Code)
	}
	// An S3 PaaS may reuse the name of a Kubernetes one; the same type may not.
	same := url.Values{"name": {"staging"}, "mode": {"connect"}, "endpoint": {"http://minio:9000"}, "access_key": {"a"}, "secret_key": {"s"}}
	if w = c.do("POST", "/c/dev/paas/s3", same); w.Code != 303 {
		t.Fatalf("same name in another section: %d %s", w.Code, w.Body.String())
	}
	if w = c.do("POST", "/c/dev/paas/s3", same); w.Code != 409 {
		t.Fatalf("same name in the same section: %d", w.Code)
	}
	if w = c.do("GET", "/c/dev/paas/s3/staging", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "minio") {
		t.Fatalf("s3 edit page: %d", w.Code)
	}
	if w = c.do("POST", "/c/dev/paas/s3/staging/delete", nil); !strings.Contains(loc(w), "msg=") {
		t.Fatalf("s3 delete: %s", loc(w))
	}
	if w = c.do("GET", "/c/dev/paas/kubernetes/staging", nil); w.Code != 200 {
		t.Fatalf("the cluster must survive the S3 delete: %d", w.Code)
	}
	// A context that still has a PaaS cannot be deleted.
	if w = c.do("POST", "/c/dev/delete", nil); !strings.Contains(loc(w), "PaaS") {
		t.Fatalf("delete guard: %s", loc(w))
	}
	if w = c.do("POST", "/c/dev/paas/kubernetes/staging/delete", nil); !strings.Contains(loc(w), "msg=") {
		t.Fatalf("delete: %s", loc(w))
	}
	if w = c.do("POST", "/c/dev/delete", nil); strings.Contains(loc(w), "err=") {
		t.Fatalf("delete context after PaaS removal: %s", loc(w))
	}
}

type okInstaller struct{ installed []string }

func (o *okInstaller) Install(_ context.Context, r engine.Request) (*engine.Result, error) {
	o.installed = append(o.installed, r.Namespace+"/"+r.Release)
	return &engine.Result{Status: "applied"}, nil
}
func (o *okInstaller) Uninstall(context.Context, string, string, bool) (*engine.Result, error) {
	return &engine.Result{}, nil
}

func TestS3PaasNeedsAClusterAndRendersEverywhere(t *testing.T) {
	db, k := store.NewMemory(), kv.NewMemory()
	box, _ := credbox.New("a-long-enough-passphrase")
	inst := &okInstaller{}
	ps := paas.New(db, box, inst)
	ps.Sync = true
	ps.Check = func(context.Context, *rest.Config) (string, error) { return "Kubernetes v1.36.1", nil }
	ps.CheckS3 = func(context.Context, string, string, string, string, bool) error { return nil }
	c := &client{t: t, h: New(db, contexts.New(db, k), ps).Handler()}
	c.do("POST", "/setup", url.Values{"username": {"admin"}, "password": {"correct horse battery"}, "confirm": {"correct horse battery"}})

	// No cluster yet: the dialog says so and an install is refused.
	w := c.do("GET", "/c/default/paas/s3", nil)
	if !strings.Contains(w.Body.String(), "Installing needs a Kubernetes cluster") || !strings.Contains(w.Body.String(), "disabled") {
		t.Fatalf("hint missing: %s", w.Body.String())
	}
	install := url.Values{"type": {"s3"}, "name": {"garage"}, "mode": {"install"}, "cluster": {"dev-01"}, "source_kind": {"git"}, "source_url": {paas.DefaultGarageChart}}
	if w = c.do("POST", "/c/default/paas/s3", install); w.Code != 422 || !strings.Contains(w.Body.String(), "add one first") && !strings.Contains(w.Body.String(), "not a Kubernetes PaaS") {
		t.Fatalf("install without cluster: %d", w.Code)
	}
	// Connecting to an existing S3 needs no cluster.
	w = c.do("POST", "/c/default/paas/s3", url.Values{"type": {"s3"}, "name": {"minio"}, "mode": {"connect"}, "endpoint": {"http://minio:9000"}, "access_key": {"a"}, "secret_key": {"s3-secret"}})
	if w.Code != 303 {
		t.Fatalf("connect: %d %s", w.Code, w.Body.String())
	}
	// With a cluster the dialog offers it and the install goes through.
	if w = c.do("POST", "/c/default/paas/kubernetes", url.Values{"type": {"kubernetes"}, "name": {"dev-01"}, "method": {"token"}, "server_token": {"https://k8s.example.com:6443"}, "token": {"t"}}); w.Code != 303 {
		t.Fatalf("cluster: %d %s", w.Code, w.Body.String())
	}
	if w = c.do("GET", "/c/default/paas/s3", nil); !strings.Contains(w.Body.String(), `<option value="dev-01"`) {
		t.Fatalf("cluster not offered: %s", w.Body.String())
	}
	if w = c.do("POST", "/c/default/paas/s3", install); w.Code != 303 || len(inst.installed) != 1 || inst.installed[0] != "shirimiri-default/garage-garage" {
		t.Fatalf("install: %d %v", w.Code, inst.installed)
	}
	list := c.do("GET", "/c/default/paas/s3", nil).Body.String()
	if !strings.Contains(list, "Installed on dev-01") || strings.Contains(list, "s3-secret") {
		t.Fatalf("list: %s", list)
	}
	for _, n := range []string{"s3/minio", "s3/garage", "kubernetes/dev-01"} {
		if w = c.do("GET", "/c/default/paas/"+n, nil); w.Code != 200 || strings.Contains(w.Body.String(), "s3-secret") {
			t.Fatalf("edit page %s: %d", n, w.Code)
		}
	}
	// The cluster that hosts garage cannot be deleted; the message says why.
	if w = c.do("POST", "/c/default/paas/kubernetes/dev-01/delete", nil); !strings.Contains(loc(w), "err=") || !strings.Contains(loc(w), "garage") {
		t.Fatalf("cluster delete: %s", loc(w))
	}
	if w = c.do("POST", "/c/default/paas/s3/garage/delete", nil); !strings.Contains(loc(w), "msg=") {
		t.Fatalf("uninstall: %s", loc(w))
	}
	if w = c.do("POST", "/c/default/paas/kubernetes/dev-01/delete", nil); !strings.Contains(loc(w), "msg=") {
		t.Fatalf("cluster delete after: %s", loc(w))
	}
}

func TestEnvironmentsInAContext(t *testing.T) {
	c, _, _ := loggedIn(t)
	c.do("POST", "/settings/contexts", url.Values{"name": {"qa"}, "color": {"#aabbcc"}})
	add := func(name string) *httptest.ResponseRecorder {
		return c.do("POST", "/c/qa/environments", url.Values{"name": {name}, "description": {"first"}})
	}
	if w := add("staging"); w.Code != 303 {
		t.Fatalf("create: %d", w.Code)
	}
	if w := add("Staging"); w.Code != 409 {
		t.Errorf("duplicate: %d", w.Code)
	}
	if w := add("bad name"); w.Code != 422 {
		t.Errorf("invalid: %d", w.Code)
	}
	if w := c.do("POST", "/c/nope/environments", url.Values{"name": {"x"}}); w.Code != 303 || !strings.Contains(loc(w), "err=") {
		t.Errorf("unknown context: %d %s", w.Code, loc(w))
	}
	if b := c.do("GET", "/c/qa", nil).Body.String(); !strings.Contains(b, "staging") || !strings.Contains(b, "first") {
		t.Error("environment not listed")
	}
	// the menu lists them under a collapsible heading on every page of the context
	if b := c.do("GET", "/c/qa/paas/s3", nil).Body.String(); !strings.Contains(b, `<summary class="side-label sub">Environments</summary>`) || !strings.Contains(b, `class="sub">staging</a>`) {
		t.Error("environment missing from the menu")
	}
	// the same name can exist in another context
	if w := c.do("POST", "/c/default/environments", url.Values{"name": {"staging"}}); w.Code != 303 {
		t.Errorf("same name elsewhere: %d", w.Code)
	}
	if w := c.do("POST", "/c/qa/delete", nil); !strings.Contains(loc(w), "err=") {
		t.Errorf("context deleted with environments: %s", loc(w))
	}
	c.do("POST", "/c/qa/environments/staging/delete", nil)
	if b := c.do("GET", "/c/qa", nil).Body.String(); strings.Contains(b, "first") {
		t.Error("environment not deleted")
	}
	if w := c.do("POST", "/c/qa/delete", nil); strings.Contains(loc(w), "err=") {
		t.Errorf("empty context not deletable: %s", loc(w))
	}
}
