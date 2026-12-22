package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ninoamine/shirimiri/internal/cache"
	"github.com/ninoamine/shirimiri/internal/engine"
	"github.com/ninoamine/shirimiri/internal/kv"
)

func TestAuthAndRender(t *testing.T) {
	if _, err := New(&engine.Engine{}, ""); err == nil {
		t.Fatal("empty token must be rejected")
	}
	h, _ := New(&engine.Engine{Cache: &cache.Cache{KV: kv.NewMemory(), Work: t.TempDir()}}, "s3cret")
	do := func(tok, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/installs", strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	body := `{"release":"web","chart":"../../testdata/chart","set":["replicas=4"],"renderOnly":true}`
	if c := do("", body).Code; c != http.StatusUnauthorized {
		t.Fatalf("no token: %d", c)
	}
	if c := do("wrong", body).Code; c != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", c)
	}
	w := do("s3cret", body)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `replicas: \"4\"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if c := do("s3cret", `{"nope":1}`).Code; c != 400 {
		t.Fatalf("unknown field: %d", c)
	}
	del := httptest.NewRecorder()
	h.ServeHTTP(del, httptest.NewRequest("DELETE", "/v1/installs/web", nil))
	if del.Code != http.StatusUnauthorized {
		t.Fatalf("DELETE without token: %d", del.Code)
	}
	hz := httptest.NewRecorder()
	h.ServeHTTP(hz, httptest.NewRequest("GET", "/healthz", nil))
	if hz.Code != 200 {
		t.Fatal("healthz must be open")
	}
}
