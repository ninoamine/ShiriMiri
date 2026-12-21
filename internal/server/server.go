// Package server exposes the engine over a small authenticated HTTP API.
package server

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/ninoamine/shirimiri/internal/engine"
)

// New returns the API handler. Every route except /healthz needs
// "Authorization: Bearer <token>". An empty token is rejected: there is no
// anonymous mode, because this API can apply manifests to a cluster.
func New(e *engine.Engine, token string) (http.Handler, error) {
	if token == "" {
		return nil, errNoToken
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("POST /v1/installs", func(w http.ResponseWriter, r *http.Request) {
		var req engine.Request
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		res, err := e.Install(r.Context(), req)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "result": res})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("DELETE /v1/installs/{release}", func(w http.ResponseWriter, r *http.Request) {
		res, err := e.Uninstall(r.Context(), r.PathValue("release"), r.URL.Query().Get("namespace"), r.URL.Query().Get("dryRun") == "true")
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "result": res})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	return auth(token, mux), nil
}

type tokenErr string

func (e tokenErr) Error() string { return string(e) }

const errNoToken = tokenErr("an admin token is required (set SHIRIMIRI_TOKEN)")

func auth(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
