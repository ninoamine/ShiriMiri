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
	return &client{t: t, h: New(db, contexts.New(db, k), paas.New(db, nil)).Handler()}, db, k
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
	ps := paas.New(db, box)
	ps.Check = func(context.Context, *rest.Config) (string, error) { return "Kubernetes v1.36.1", nil }
	c := &client{t: t, h: New(db, contexts.New(db, k), ps).Handler()}
	c.do("POST", "/setup", url.Values{"username": {"admin"}, "password": {"correct horse battery"}, "confirm": {"correct horse battery"}})
	c.do("POST", "/settings/contexts", url.Values{"name": {"dev"}, "color": {"#112233"}})

	w := c.do("GET", "/c/dev/paas", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "No PaaS in this context yet") || !strings.Contains(w.Body.String(), `href="/c/dev/paas"`) {
		t.Fatalf("empty list: %d %s", w.Code, w.Body.String())
	}
	// A refused form re-opens the dialog with the error and never echoes the token.
	w = c.do("POST", "/c/dev/paas", url.Values{"name": {"k"}, "method": {"token"}, "server_token": {"http://insecure"}, "token": {"tok-secret"}})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "https URL") || !strings.Contains(w.Body.String(), `<dialog id="add" open>`) || strings.Contains(w.Body.String(), "tok-secret") {
		t.Fatalf("refused: %d", w.Code)
	}
	w = c.do("POST", "/c/dev/paas", url.Values{"name": {"staging"}, "method": {"token"}, "server_token": {"https://k8s.example.com:6443"}, "token": {"tok-secret"}})
	if w.Code != 303 {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	w = c.do("GET", "/c/dev/paas", nil)
	if !strings.Contains(w.Body.String(), "https://k8s.example.com:6443") || !strings.Contains(w.Body.String(), "Kubernetes v1.36.1") || strings.Contains(w.Body.String(), "tok-secret") {
		t.Fatalf("list: %s", w.Body.String())
	}
	if w = c.do("GET", "/c/dev/paas/staging", nil); w.Code != 200 || strings.Contains(w.Body.String(), "tok-secret") {
		t.Fatalf("edit page: %d", w.Code)
	}
	if w = c.do("POST", "/c/dev/paas/staging", url.Values{"server": {"https://k8s2.example.com:6443"}}); w.Code != 303 {
		t.Fatalf("update: %d", w.Code)
	}
	// A context that still has a PaaS cannot be deleted.
	if w = c.do("POST", "/c/dev/delete", nil); !strings.Contains(loc(w), "PaaS") {
		t.Fatalf("delete guard: %s", loc(w))
	}
	if w = c.do("POST", "/c/dev/paas/staging/delete", nil); !strings.Contains(loc(w), "msg=") {
		t.Fatalf("delete: %s", loc(w))
	}
	if w = c.do("POST", "/c/dev/delete", nil); strings.Contains(loc(w), "err=") {
		t.Fatalf("delete context after PaaS removal: %s", loc(w))
	}
}
