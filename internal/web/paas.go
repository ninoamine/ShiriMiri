package web

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/ninoamine/shirimiri/internal/paas"
	"github.com/ninoamine/shirimiri/internal/store"
)

func statusClass(s string) string {
	switch s {
	case paas.StatusConnected, paas.StatusInstalled:
		return "ok"
	case paas.StatusInstalling:
		return "busy"
	}
	return "bad"
}

func (u *UI) paasContext(w http.ResponseWriter, r *http.Request) *store.Context {
	c, err := u.Contexts.Get(r.Context(), r.PathValue("name"))
	if errors.Is(err, store.ErrNotFound) {
		redirect(w, r, "/settings/contexts", "", "That context does not exist.")
		return nil
	}
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return nil
	}
	return c
}

func (u *UI) renderPaasList(w http.ResponseWriter, r *http.Request, status int, c *store.Context, v *view) {
	list, err := u.Paas.List(r.Context(), c.Name)
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	v.Context, v.Current, v.Paas, v.DefChart = c, c.Name, list, paas.DefaultGarageChart
	for _, p := range list {
		if p.Type == paas.TypeKubernetes {
			v.Clusters = append(v.Clusters, p.Name)
		}
	}
	v.KeyOK = u.Paas.Box != nil
	u.render(w, r, status, "paas", v)
}

func (u *UI) paasList(w http.ResponseWriter, r *http.Request) {
	if c := u.paasContext(w, r); c != nil {
		u.renderPaasList(w, r, http.StatusOK, c, &view{})
	}
}

func paasInput(r *http.Request, ctxName string) paas.Input {
	server := r.FormValue("server")
	if r.FormValue("method") == paas.MethodToken && r.FormValue("server_token") != "" { // the add dialog has one field per method
		server = r.FormValue("server_token")
	}
	return paas.Input{Context: ctxName, Name: r.FormValue("name"), Type: r.FormValue("type"),
		Method: r.FormValue("method"), Kubeconfig: r.FormValue("kubeconfig"), KubeCtx: r.FormValue("kube_context"), Server: server,
		Token: r.FormValue("token"), CA: r.FormValue("ca"),
		Mode: r.FormValue("mode"), Endpoint: r.FormValue("endpoint"), Region: r.FormValue("region"), Access: r.FormValue("access_key"),
		SecretKey: r.FormValue("secret_key"), PathStyle: r.FormValue("addressing"), Cluster: r.FormValue("cluster"),
		SourceKind: r.FormValue("source_kind"), SourceURL: r.FormValue("source_url"), SourceEP: r.FormValue("source_endpoint"),
		CredUser: r.FormValue("cred_user"), CredSecret: r.FormValue("cred_secret")}
}

// paasForm echoes what was typed, never a secret.
func paasForm(r *http.Request) map[string]string {
	m := map[string]string{"open": "1"}
	for _, k := range []string{"name", "type", "method", "kube_context", "server", "ca", "mode", "endpoint", "region", "access_key",
		"addressing", "cluster", "source_kind", "source_url", "source_endpoint", "cred_user"} {
		m[k] = r.FormValue(k)
	}
	if r.FormValue("method") == paas.MethodToken && r.FormValue("server_token") != "" {
		m["server"] = r.FormValue("server_token")
	}
	return m
}

func paasErr(err error) (string, int) {
	switch {
	case errors.Is(err, paas.ErrInvalid):
		return strings.TrimPrefix(err.Error(), "invalid: "), http.StatusUnprocessableEntity
	case errors.Is(err, store.ErrExists):
		return "A PaaS with this name already exists in this context.", http.StatusConflict
	case errors.Is(err, store.ErrNotFound):
		return "That PaaS does not exist.", http.StatusNotFound
	}
	log.Printf("paas: %v", err)
	return "Could not complete the action: " + err.Error(), http.StatusInternalServerError
}

func (u *UI) paasCreate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	c := u.paasContext(w, r)
	if c == nil {
		return
	}
	in := paasInput(r, c.Name)
	if err := u.Paas.Create(r.Context(), in); err != nil {
		msg, status := paasErr(err)
		u.renderPaasList(w, r, status, c, &view{Err: msg, Form: paasForm(r)})
		return
	}
	redirect(w, r, "/c/"+url.PathEscape(c.Name)+"/paas", "PaaS added.", "")
}

func (u *UI) paasEdit(w http.ResponseWriter, r *http.Request) {
	c := u.paasContext(w, r)
	if c == nil {
		return
	}
	p, err := u.Paas.Get(r.Context(), c.Name, r.PathValue("paas"))
	if err != nil {
		redirect(w, r, "/c/"+url.PathEscape(c.Name)+"/paas", "", "That PaaS does not exist.")
		return
	}
	u.render(w, r, http.StatusOK, "paas_edit", &view{Context: c, Current: c.Name, One: p, KeyOK: u.Paas.Box != nil})
}

func (u *UI) paasUpdate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	c := u.paasContext(w, r)
	if c == nil {
		return
	}
	in := paasInput(r, c.Name)
	in.Name = r.PathValue("paas")
	if err := u.Paas.Update(r.Context(), in); err != nil {
		msg, status := paasErr(err)
		p, gerr := u.Paas.Get(r.Context(), c.Name, in.Name)
		if gerr != nil {
			redirect(w, r, "/c/"+url.PathEscape(c.Name)+"/paas", "", msg)
			return
		}
		u.render(w, r, status, "paas_edit", &view{Context: c, Current: c.Name, One: p, Err: msg, Form: paasForm(r), KeyOK: u.Paas.Box != nil})
		return
	}
	redirect(w, r, "/c/"+url.PathEscape(c.Name)+"/paas", "PaaS saved.", "")
}

func (u *UI) paasDelete(w http.ResponseWriter, r *http.Request) {
	c := u.paasContext(w, r)
	if c == nil {
		return
	}
	if err := u.Paas.Delete(r.Context(), c.Name, r.PathValue("paas"), r.FormValue("force") == "1"); err != nil {
		msg, _ := paasErr(err)
		redirect(w, r, "/c/"+url.PathEscape(c.Name)+"/paas", "", msg)
		return
	}
	redirect(w, r, "/c/"+url.PathEscape(c.Name)+"/paas", "PaaS deleted.", "")
}
