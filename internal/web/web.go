// Package web is the server-rendered UI: login, contexts, settings. It uses Go
// templates and one small stylesheet, so there is no JavaScript build and
// nothing to download at runtime.
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/ninoamine/shirimiri/internal/contexts"
	"github.com/ninoamine/shirimiri/internal/paas"
	"github.com/ninoamine/shirimiri/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

const (
	cookieName  = "shirimiri_session"
	sessionLife = 12 * time.Hour
	minPassword = 10
)

type UI struct {
	Store    store.Store
	Contexts *contexts.Service
	Paas     *paas.Service
	pages    map[string]*template.Template
	static   http.Handler
}

type ctxKey struct{}

func New(s store.Store, c *contexts.Service, p *paas.Service) *UI {
	u := &UI{Store: s, Contexts: c, Paas: p, pages: map[string]*template.Template{}}
	funcs := template.FuncMap{
		"ttlSeconds": func(d time.Duration) int { return int(d / time.Second) },
		"labels": func(m map[string]string) string {
			var b strings.Builder
			for _, k := range sortedKeys(m) {
				b.WriteString(k + "=" + m[k] + "\n")
			}
			return b.String()
		},
		"sorted":      sortedKeys,
		"ago":         ago,
		"statusClass": statusClass,
	}
	for _, p := range []string{"login", "setup", "contexts", "context", "settings", "paas", "paas_edit", "buckets"} {
		u.pages[p] = template.Must(template.New("").Funcs(funcs).ParseFS(assets, "templates/base.html", "templates/"+p+".html"))
	}
	u.static = http.FileServerFS(assets)
	return u
}

// Handler serves the UI routes.
func (u *UI) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", u.static)
	mux.HandleFunc("GET /login", u.loginPage)
	mux.HandleFunc("POST /login", u.login)
	mux.HandleFunc("GET /setup", u.setupPage)
	mux.HandleFunc("POST /setup", u.setup)
	mux.HandleFunc("POST /logout", u.authed(u.logout))
	mux.HandleFunc("GET /{$}", u.authed(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/settings/contexts", http.StatusSeeOther)
	}))
	mux.HandleFunc("GET /settings/contexts", u.authed(u.list))
	mux.HandleFunc("GET /contexts", u.authed(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/settings/contexts", http.StatusSeeOther)
	}))
	mux.HandleFunc("GET /settings", u.authed(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/settings/general", http.StatusSeeOther)
	}))
	mux.HandleFunc("POST /settings/contexts", u.authed(u.create))
	mux.HandleFunc("GET /c/{name}", u.authed(u.detail))
	mux.HandleFunc("POST /c/{name}", u.authed(u.update))
	mux.HandleFunc("POST /c/{name}/delete", u.authed(u.remove))
	mux.HandleFunc("POST /c/{name}/environments", u.authed(u.envCreate))
	mux.HandleFunc("POST /c/{name}/environments/{env}/delete", u.authed(u.envDelete))
	mux.HandleFunc("GET /c/{name}/paas", u.authed(u.paasIndex))
	mux.HandleFunc("GET /c/{name}/paas/{type}", u.authed(u.paasList))
	mux.HandleFunc("POST /c/{name}/paas/{type}", u.authed(u.paasCreate))
	mux.HandleFunc("GET /c/{name}/paas/{type}/{paas}", u.authed(u.paasEdit))
	mux.HandleFunc("POST /c/{name}/paas/{type}/{paas}", u.authed(u.paasUpdate))
	mux.HandleFunc("POST /c/{name}/paas/{type}/{paas}/delete", u.authed(u.paasDelete))
	mux.HandleFunc("GET /c/{name}/paas/{type}/{paas}/buckets", u.authed(u.bucketsList))
	mux.HandleFunc("POST /c/{name}/paas/{type}/{paas}/buckets/{bucket}/delete", u.authed(u.bucketDelete()))
	mux.HandleFunc("POST /c/{name}/paas/{type}/{paas}/buckets/{bucket}/rules", u.authed(u.ruleAdd()))
	mux.HandleFunc("POST /c/{name}/paas/{type}/{paas}/rules/{rule}/delete", u.authed(u.ruleDelete()))
	mux.HandleFunc("POST /c/{name}/paas/{type}/{paas}/rules/{rule}/preview", u.authed(u.ruleRun(true)))
	mux.HandleFunc("POST /c/{name}/paas/{type}/{paas}/rules/{rule}/run", u.authed(u.ruleRun(false)))
	mux.HandleFunc("GET /settings/general", u.authed(u.settings))
	mux.HandleFunc("POST /settings/general", u.authed(u.saveSettings))
	mux.HandleFunc("POST /cache/refresh", u.authed(u.refresh))
	return sameOrigin(mux)
}

// sameOrigin rejects cross-site form posts. SameSite=Lax cookies already stop
// most of them; this covers browsers that send Origin or Fetch Metadata.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
			if o := r.Header.Get("Origin"); o != "" {
				if ou, err := url.Parse(o); err != nil || ou.Host != r.Host {
					http.Error(w, "cross-site request refused", http.StatusForbidden)
					return
				}
			}
		}
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

type view struct {
	Page      string
	User      string
	Current   string // selected context name
	Contexts  []store.Context
	Context   *store.Context
	Envs      []store.Environment
	SideEnvs  []store.Environment // environments of the selected context, for the menu
	Paas      []store.Paas
	One       *store.Paas
	KeyOK     bool
	PaasType  string // kubernetes | s3: the section of the PaaS menu
	PaasLabel string
	Base      string   // URL of that section
	Clusters  []string // names of the context's Kubernetes PaaS
	DefChart  string
	Msg, Err  string
	CacheUp   bool
	TTL       time.Duration
	Form      map[string]string
	CSRFNote  string
	NextAfter string

	BucketsBase string
	Buckets     []paas.Bucket
	Rules       map[string][]paas.CleanRule
	Report      []paas.Folder
	ReportRule  string
	ReportDry   bool
	ReportShown bool
}

func (u *UI) render(w http.ResponseWriter, r *http.Request, status int, page string, v *view) {
	v.Page = page
	if usr, ok := r.Context().Value(ctxKey{}).(*store.User); ok {
		v.User = usr.Name
		if cs, err := u.Contexts.List(r.Context()); err == nil {
			v.Contexts = cs
		}
		if v.Current != "" {
			if es, err := u.Contexts.ListEnvironments(r.Context(), v.Current); err == nil {
				v.SideEnvs = es
			}
		}
	}
	if v.Msg == "" {
		v.Msg = r.URL.Query().Get("msg")
	}
	if v.Err == "" {
		v.Err = r.URL.Query().Get("err")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := u.pages[page].ExecuteTemplate(w, "base", v); err != nil {
		log.Printf("render %s: %v", page, err)
	}
}

func redirect(w http.ResponseWriter, r *http.Request, path, msg, errMsg string) {
	q := url.Values{}
	if msg != "" {
		q.Set("msg", msg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// ---- authentication ----

func hashToken(t string) []byte { h := sha256.Sum256([]byte(t)); return h[:] }

func secure(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func (u *UI) startSession(w http.ResponseWriter, r *http.Request, id int64) error {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	exp := time.Now().Add(sessionLife)
	if err := u.Store.CreateSession(r.Context(), hashToken(tok), id, exp); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", Expires: exp, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: secure(r)})
	return nil
}

func (u *UI) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, err := u.Store.CountUsers(r.Context())
		if err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		if n == 0 {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		c, err := r.Cookie(cookieName)
		if err == nil {
			if usr, err := u.Store.SessionUser(r.Context(), hashToken(c.Value)); err == nil {
				next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, usr)))
				return
			}
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
}

func (u *UI) loginPage(w http.ResponseWriter, r *http.Request) {
	if n, err := u.Store.CountUsers(r.Context()); err == nil && n == 0 {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	u.render(w, r, http.StatusOK, "login", &view{})
}

// A real bcrypt hash of nothing in particular, compared against when the user
// does not exist so that both cases cost the same.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("shirimiri"), bcrypt.DefaultCost)

func (u *UI) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	name, pass := strings.TrimSpace(r.FormValue("username")), r.FormValue("password")
	usr, err := u.Store.UserByName(r.Context(), name)
	hash := dummyHash
	if err == nil {
		hash = []byte(usr.Hash)
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(pass)) != nil || err != nil {
		u.render(w, r, http.StatusUnauthorized, "login", &view{Err: "Wrong username or password.", Form: map[string]string{"username": name}})
		return
	}
	if err := u.startSession(w, r, usr.ID); err != nil {
		http.Error(w, "could not start a session", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/settings/contexts", http.StatusSeeOther)
}

func (u *UI) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		_ = u.Store.DeleteSession(r.Context(), hashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (u *UI) setupPage(w http.ResponseWriter, r *http.Request) {
	if n, err := u.Store.CountUsers(r.Context()); err != nil || n > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	u.render(w, r, http.StatusOK, "setup", &view{})
}

func (u *UI) setup(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	name, pass := strings.TrimSpace(r.FormValue("username")), r.FormValue("password")
	form := map[string]string{"username": name}
	fail := func(msg string) { u.render(w, r, http.StatusUnprocessableEntity, "setup", &view{Err: msg, Form: form}) }
	switch {
	case name == "" || len(name) > 64:
		fail("Choose a username of up to 64 characters.")
		return
	case len(pass) < minPassword:
		fail("The password needs at least " + strconv.Itoa(minPassword) + " characters.")
		return
	case len(pass) > 72:
		fail("The password can be at most 72 bytes long.")
		return
	case pass != r.FormValue("confirm"):
		fail("The two passwords differ.")
		return
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		fail("Could not hash the password.")
		return
	}
	if err := u.Store.CreateFirstUser(r.Context(), name, string(h)); err != nil {
		if errors.Is(err, store.ErrExists) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		fail("Could not save the account.")
		return
	}
	usr, err := u.Store.UserByName(r.Context(), name)
	if err == nil {
		_ = u.startSession(w, r, usr.ID)
	}
	http.Redirect(w, r, "/settings/contexts", http.StatusSeeOther)
}

// ---- contexts ----

func (u *UI) list(w http.ResponseWriter, r *http.Request) {
	u.render(w, r, http.StatusOK, "contexts", &view{CacheUp: u.Contexts.CacheUp(r.Context()), Form: map[string]string{"color": contexts.DefaultColor}})
}

func formContext(r *http.Request, name string) (store.Context, error) {
	labels, err := contexts.ParseLabels(r.FormValue("labels"))
	return store.Context{Name: name, Description: r.FormValue("description"), Color: r.FormValue("color"), Labels: labels}, err
}

func formMap(r *http.Request) map[string]string {
	return map[string]string{"name": r.FormValue("name"), "description": r.FormValue("description"),
		"color": r.FormValue("color"), "labels": r.FormValue("labels")}
}

func (u *UI) create(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	c, err := formContext(r, r.FormValue("name"))
	if err == nil {
		err = u.Contexts.Create(r.Context(), c)
	}
	if err != nil {
		msg := err.Error()
		status := http.StatusUnprocessableEntity
		if errors.Is(err, store.ErrExists) {
			msg, status = "A context with this name already exists (names are not case sensitive).", http.StatusConflict
		} else if !errors.Is(err, contexts.ErrInvalid) {
			msg, status = "Could not save the context.", http.StatusInternalServerError
			log.Printf("create context: %v", err)
		}
		u.render(w, r, status, "contexts", &view{Err: strings.TrimPrefix(msg, "invalid: "), Form: formMap(r), CacheUp: u.Contexts.CacheUp(r.Context())})
		return
	}
	redirect(w, r, "/c/"+url.PathEscape(c.Name), "Context created.", "")
}

func (u *UI) detail(w http.ResponseWriter, r *http.Request) {
	c, err := u.Contexts.Get(r.Context(), r.PathValue("name"))
	if errors.Is(err, store.ErrNotFound) {
		redirect(w, r, "/settings/contexts", "", "That context does not exist.")
		return
	}
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	u.renderContext(w, r, http.StatusOK, c, &view{})
}

func (u *UI) renderContext(w http.ResponseWriter, r *http.Request, status int, c *store.Context, v *view) {
	envs, err := u.Contexts.ListEnvironments(r.Context(), c.Name)
	if err != nil {
		log.Printf("list environments: %v", err)
	}
	v.Context, v.Current, v.Envs = c, c.Name, envs
	u.render(w, r, status, "context", v)
}

func (u *UI) envCreate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	cur, err := u.Contexts.Get(r.Context(), r.PathValue("name"))
	if err != nil {
		redirect(w, r, "/settings/contexts", "", "That context does not exist.")
		return
	}
	err = u.Contexts.CreateEnvironment(r.Context(), store.Environment{Context: cur.Name, Name: r.FormValue("name"), Description: r.FormValue("description")})
	if err != nil {
		msg, status := "Could not save the environment.", http.StatusInternalServerError
		switch {
		case errors.Is(err, store.ErrExists):
			msg, status = "An environment with this name already exists in this context (names are not case sensitive).", http.StatusConflict
		case errors.Is(err, contexts.ErrInvalid):
			msg, status = strings.TrimPrefix(err.Error(), "invalid: "), http.StatusUnprocessableEntity
		default:
			log.Printf("create environment: %v", err)
		}
		u.renderContext(w, r, status, cur, &view{Err: msg, Form: map[string]string{"env_name": r.FormValue("name"), "env_description": r.FormValue("description")}})
		return
	}
	redirect(w, r, "/c/"+url.PathEscape(cur.Name), "Environment created.", "")
}

func (u *UI) envDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := u.Contexts.DeleteEnvironment(r.Context(), name, r.PathValue("env")); err != nil && !errors.Is(err, store.ErrNotFound) {
		log.Printf("delete environment: %v", err)
		redirect(w, r, "/c/"+url.PathEscape(name), "", "Could not delete the environment.")
		return
	}
	redirect(w, r, "/c/"+url.PathEscape(name), "Environment deleted.", "")
}

func (u *UI) update(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	name := r.PathValue("name")
	cur, err := u.Contexts.Get(r.Context(), name)
	if err != nil {
		redirect(w, r, "/settings/contexts", "", "That context does not exist.")
		return
	}
	c, err := formContext(r, cur.Name)
	if err == nil {
		err = u.Contexts.Update(r.Context(), c)
	}
	if err != nil {
		msg := "Could not save the context."
		status := http.StatusInternalServerError
		if errors.Is(err, contexts.ErrInvalid) {
			msg, status = strings.TrimPrefix(err.Error(), "invalid: "), http.StatusUnprocessableEntity
		} else {
			log.Printf("update context: %v", err)
		}
		edited := *cur
		edited.Description, edited.Color = r.FormValue("description"), r.FormValue("color")
		u.renderContext(w, r, status, &edited, &view{Err: msg, Form: formMap(r)})
		return
	}
	redirect(w, r, "/c/"+url.PathEscape(cur.Name), "Context saved.", "")
}

func (u *UI) remove(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := u.Contexts.Delete(r.Context(), name); err != nil {
		msg := "Could not delete the context."
		if errors.Is(err, contexts.ErrInvalid) {
			msg = strings.TrimPrefix(err.Error(), "invalid: ")
		}
		redirect(w, r, "/c/"+url.PathEscape(name), "", msg)
		return
	}
	redirect(w, r, "/settings/contexts", "Context deleted.", "")
}

// ---- settings and cache ----

func (u *UI) settings(w http.ResponseWriter, r *http.Request) {
	u.render(w, r, http.StatusOK, "settings", &view{TTL: u.Contexts.TTL(), CacheUp: u.Contexts.CacheUp(r.Context())})
}

func (u *UI) saveSettings(w http.ResponseWriter, r *http.Request) {
	secs, err := strconv.Atoi(strings.TrimSpace(r.FormValue("ttl")))
	if err == nil {
		err = u.Contexts.SetTTL(r.Context(), time.Duration(secs)*time.Second)
	}
	if err != nil {
		msg := "Enter the lifetime as a whole number of seconds."
		if errors.Is(err, contexts.ErrInvalid) {
			msg = strings.TrimPrefix(err.Error(), "invalid: ")
		}
		u.render(w, r, http.StatusUnprocessableEntity, "settings", &view{Err: msg, TTL: u.Contexts.TTL(), CacheUp: u.Contexts.CacheUp(r.Context())})
		return
	}
	redirect(w, r, "/settings/general", "Settings saved.", "")
}

func (u *UI) refresh(w http.ResponseWriter, r *http.Request) {
	back := "/settings/contexts"
	if n := r.FormValue("next"); strings.HasPrefix(n, "/") && !strings.HasPrefix(n, "//") && !strings.Contains(n, "?") {
		back = n
	}
	if err := u.Contexts.Refresh(r.Context()); err != nil {
		redirect(w, r, back, "", err.Error()+". Data is read straight from the database.")
		return
	}
	redirect(w, r, back, "Cache refreshed.", "")
}
