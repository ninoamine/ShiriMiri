// Package paas manages the platform services (S3 stores for now) attached to a
// context. A service is either connected (it already exists somewhere) or
// installed into Kubernetes from an OCI, git or S3 chart source.
package paas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/ninoamine/shirimiri/internal/credbox"
	"github.com/ninoamine/shirimiri/internal/engine"
	"github.com/ninoamine/shirimiri/internal/source"
	"github.com/ninoamine/shirimiri/internal/store"
)

const (
	TypeS3  = "s3"
	Connect = "connect"
	Install = "install"

	StatusConnected   = "connected"
	StatusUnreachable = "unreachable"
	StatusInstalling  = "installing"
	StatusInstalled   = "installed"
	StatusFailed      = "failed"

	// DefaultGarageChart is the official Garage chart, prefilled in the UI.
	DefaultGarageChart = "git+https://git.deuxfleurs.fr/Deuxfleurs/garage.git?ref=v2.6.0&path=script/helm/garage"

	NamespacePrefix = "shirimiri-"
)

var (
	ErrInvalid = errors.New("invalid")
	nameRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
)

// Installer is the part of engine.Engine this package needs.
type Installer interface {
	Install(ctx context.Context, r engine.Request) (*engine.Result, error)
	Uninstall(ctx context.Context, release, namespace string, dryRun bool) (*engine.Result, error)
}

// Checker verifies a connection to an S3 service. It is a field so tests can
// replace the network call.
type Checker func(ctx context.Context, endpoint, region, access, secret string, pathStyle bool) error

// Service is safe for concurrent use.
type Service struct {
	Store     store.Store
	Box       *credbox.Box // nil: credentials cannot be stored
	Installer Installer
	Check     Checker
	Logf      func(string, ...any)
	// Sync makes installs run in the caller's goroutine (tests).
	Sync bool
}

func New(s store.Store, box *credbox.Box, inst Installer) *Service {
	return &Service{Store: s, Box: box, Installer: inst, Check: CheckS3}
}

func (s *Service) logf(f string, a ...any) {
	if s.Logf != nil {
		s.Logf(f, a...)
	}
}

// Input is what the "add" and "edit" forms submit.
type Input struct {
	Context string
	Name    string
	Mode    string // connect | install

	// connect
	Endpoint  string // URL, e.g. https://s3.eu-west-1.amazonaws.com or http://garage:3900
	Region    string
	Access    string
	Secret    string
	PathStyle string // "", "path" or "virtual"

	// install
	SourceKind string // oci | git | s3
	SourceURL  string
	SourceEP   string // endpoint, only for an s3 source
	CredUser   string
	CredSecret string
}

func invalid(f string, a ...any) error {
	return fmt.Errorf("%w: "+f, append([]any{ErrInvalid}, a...)...)
}

// Namespace returns the Kubernetes namespace used for a context.
func Namespace(contextName string) (string, error) {
	ns := NamespacePrefix + strings.ToLower(contextName)
	if len(ns) > 63 || strings.HasSuffix(ns, "-") {
		return "", invalid("the context name cannot be turned into a Kubernetes namespace (%q); rename the context or shorten it", ns)
	}
	return ns, nil
}

func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, invalid("the endpoint must be a URL like https://s3.example.com (http or https, no credentials in it)")
	}
	if p := strings.Trim(u.Path, "/"); p != "" || u.RawQuery != "" {
		return nil, invalid("the endpoint must not contain a path or query")
	}
	return u, nil
}

func validateSource(kind, ref string) error {
	prefix := map[string]string{"oci": "oci://", "git": "git+", "s3": "s3://"}[kind]
	if prefix == "" {
		return invalid("choose where the chart comes from: OCI, git or S3")
	}
	if !strings.HasPrefix(ref, prefix) || len(ref) == len(prefix) {
		return invalid("a %s source must start with %s", strings.ToUpper(kind), prefix)
	}
	if kind == "oci" {
		last := ref[strings.LastIndex(ref, "/")+1:]
		if !strings.Contains(last, ":") {
			return invalid("an OCI source needs a version tag, e.g. oci://host/repo/chart:1.2.3")
		}
	}
	return nil
}

type secretBlob struct {
	Secret string `json:"secret"`
}

func aad(ctxName, name string) string { return strings.ToLower(ctxName) + "/" + strings.ToLower(name) }

func (s *Service) seal(ctxName, name, secret string) ([]byte, error) {
	if secret == "" {
		return nil, nil
	}
	b, _ := json.Marshal(secretBlob{secret})
	out, err := s.Box.Seal(b, aad(ctxName, name))
	if err != nil {
		return nil, invalid("%v", err)
	}
	return out, nil
}

func (s *Service) open(p *store.Paas) (string, error) {
	if len(p.Secret) == 0 {
		return "", nil
	}
	b, err := s.Box.Open(p.Secret, aad(p.Context, p.Name))
	if err != nil {
		return "", err
	}
	var sb secretBlob
	if err := json.Unmarshal(b, &sb); err != nil {
		return "", err
	}
	return sb.Secret, nil
}

// build validates in and returns the row to store (without status).
func (s *Service) build(in Input, old *store.Paas) (store.Paas, string, error) {
	p := store.Paas{Context: in.Context, Name: strings.ToLower(strings.TrimSpace(in.Name)), Type: TypeS3, Mode: in.Mode, Config: map[string]string{}}
	if old != nil {
		p.Name, p.Mode = old.Name, old.Mode
	}
	if !nameRe.MatchString(p.Name) {
		return p, "", invalid("the name must be 1 to 40 lowercase letters, digits or dashes, starting and ending with a letter or digit")
	}
	secret := ""
	switch p.Mode {
	case Connect:
		u, err := parseEndpoint(in.Endpoint)
		if err != nil {
			return p, "", err
		}
		if strings.TrimSpace(in.Access) == "" {
			return p, "", invalid("the access key is required")
		}
		switch in.PathStyle {
		case "", "path", "virtual":
		default:
			return p, "", invalid("the addressing style must be automatic, path or virtual-hosted")
		}
		p.Config = map[string]string{"endpoint": u.Scheme + "://" + u.Host, "region": strings.TrimSpace(in.Region),
			"access_key": strings.TrimSpace(in.Access), "addressing": in.PathStyle}
		secret = in.Secret
		if secret == "" && old == nil {
			return p, "", invalid("the secret key is required")
		}
	case Install:
		if err := validateSource(in.SourceKind, strings.TrimSpace(in.SourceURL)); err != nil {
			return p, "", err
		}
		p.Config = map[string]string{"source_kind": in.SourceKind, "source_url": strings.TrimSpace(in.SourceURL), "cred_user": strings.TrimSpace(in.CredUser)}
		if in.SourceKind == "s3" {
			if strings.TrimSpace(in.SourceEP) != "" {
				u, err := parseEndpoint(in.SourceEP)
				if err != nil {
					return p, "", err
				}
				p.Config["source_endpoint"] = u.Scheme + "://" + u.Host
			}
		}
		secret = in.CredSecret
		if (p.Config["cred_user"] != "" || secret != "") && in.SourceKind != "git" && (p.Config["cred_user"] == "" || (secret == "" && old == nil)) {
			return p, "", invalid("give both the user (access key) and the secret, or leave both empty")
		}
		ns, err := Namespace(in.Context)
		if err != nil {
			return p, "", err
		}
		p.Namespace, p.Release = ns, "garage-"+p.Name
	default:
		return p, "", invalid("choose whether to connect to an existing S3 service or install one")
	}
	if old != nil && secret == "" { // blank keeps the stored secret
		p.Secret = old.Secret
		return p, "", nil
	}
	sealed, err := s.seal(in.Context, p.Name, secret)
	p.Secret = sealed
	return p, secret, err
}

func (s *Service) List(ctx context.Context, contextName string) ([]store.Paas, error) {
	return s.Store.ListPaas(ctx, contextName)
}

func (s *Service) Get(ctx context.Context, contextName, name string) (*store.Paas, error) {
	return s.Store.GetPaas(ctx, contextName, name)
}

// Create validates and saves a new service. A connection is checked right away
// (the row is kept either way, with the result as its status); an install
// starts in the background.
func (s *Service) Create(ctx context.Context, in Input) error {
	p, secret, err := s.build(in, nil)
	if err != nil {
		return err
	}
	if p.Mode == Connect {
		p.Status, p.Message = s.probe(ctx, p, secret)
	} else {
		p.Status = StatusInstalling
	}
	if err := s.Store.CreatePaas(ctx, p); err != nil {
		return err
	}
	if p.Mode == Install {
		s.startInstall(p, in, false)
	}
	return nil
}

// Update edits a service. Blank secrets keep the stored ones. An installed
// service is installed again with the new source.
func (s *Service) Update(ctx context.Context, in Input) error {
	old, err := s.Store.GetPaas(ctx, in.Context, in.Name)
	if err != nil {
		return err
	}
	if old.Status == StatusInstalling {
		return invalid("this service is being installed; wait for it to finish")
	}
	in.Mode = old.Mode
	p, secret, err := s.build(in, old)
	if err != nil {
		return err
	}
	if p.Mode == Connect {
		if secret == "" {
			if secret, err = s.open(old); err != nil {
				return invalid("%v", err)
			}
		}
		p.Status, p.Message = s.probe(ctx, p, secret)
	} else {
		p.Status, p.Message = StatusInstalling, ""
	}
	if err := s.Store.UpdatePaas(ctx, p); err != nil {
		return err
	}
	if p.Mode == Install {
		if in.CredSecret == "" {
			in.CredSecret, _ = s.open(old)
		}
		s.startInstall(p, in, true)
	}
	return nil
}

// Delete removes a service. An installed one is uninstalled from the cluster
// first; if that fails the row stays (marked failed) so it can be retried,
// unless force is set, which removes the record without touching the cluster.
func (s *Service) Delete(ctx context.Context, contextName, name string, force bool) error {
	p, err := s.Store.GetPaas(ctx, contextName, name)
	if err != nil {
		return err
	}
	if p.Mode == Install {
		if p.Status == StatusInstalling {
			return invalid("this service is being installed; wait for it to finish")
		}
		if s.Installer == nil {
			return errors.New("no Kubernetes installer configured")
		}
		if force {
			// Remove the record only; whatever is in the cluster stays there.
		} else if _, err := s.Installer.Uninstall(ctx, p.Release, p.Namespace, false); err != nil && !strings.Contains(err.Error(), "not found") {
			p.Status, p.Message = StatusFailed, "uninstall failed: "+err.Error()
			_ = s.Store.UpdatePaas(ctx, *p)
			return fmt.Errorf("uninstall %s: %w", p.Release, err)
		}
	}
	return s.Store.DeletePaas(ctx, contextName, name)
}

// HasPaas reports whether a context still owns any service.
func (s *Service) HasPaas(ctx context.Context, contextName string) (bool, error) {
	l, err := s.Store.ListPaas(ctx, contextName)
	return len(l) > 0, err
}

// Recover marks installs that a restart interrupted as failed.
func (s *Service) Recover(ctx context.Context) error { return s.Store.InterruptedPaas(ctx) }

func (s *Service) probe(ctx context.Context, p store.Paas, secret string) (status, msg string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := s.Check(ctx, p.Config["endpoint"], p.Config["region"], p.Config["access_key"], secret, p.Config["addressing"] != "virtual")
	if err != nil {
		return StatusUnreachable, err.Error()
	}
	return StatusConnected, ""
}

func (s *Service) startInstall(p store.Paas, in Input, force bool) {
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		status, msg := StatusInstalled, ""
		if err := s.install(ctx, p, in, force); err != nil {
			status, msg = StatusFailed, err.Error()
			s.logf("paas %s/%s install: %v", p.Context, p.Name, err)
		}
		cur, err := s.Store.GetPaas(ctx, p.Context, p.Name)
		if err != nil { // deleted meanwhile
			return
		}
		cur.Status, cur.Message = status, msg
		if err := s.Store.UpdatePaas(ctx, *cur); err != nil {
			s.logf("paas %s/%s status: %v", p.Context, p.Name, err)
		}
	}
	if s.Sync {
		run()
		return
	}
	go run()
}

func (s *Service) install(ctx context.Context, p store.Paas, in Input, force bool) error {
	if s.Installer == nil {
		return errors.New("no Kubernetes installer configured")
	}
	req := engine.Request{Release: p.Release, Chart: p.Config["source_url"], Namespace: p.Namespace,
		CreateNamespace: true, Force: force, Refresh: force}
	user, secret := p.Config["cred_user"], in.CredSecret
	switch p.Config["source_kind"] {
	case "oci":
		if user != "" {
			if u, err := url.Parse(p.Config["source_url"]); err == nil {
				req.Auth = &source.Auth{OCIHost: u.Host, OCIUser: user, OCIPass: secret}
			}
		}
	case "git":
		if secret != "" {
			if u, err := url.Parse(strings.TrimPrefix(p.Config["source_url"], "git+")); err == nil {
				req.Auth = &source.Auth{GitHost: u.Hostname(), GitToken: secret}
			}
		}
	case "s3":
		a := source.AuthFromEnv()
		a.S3Access, a.S3Secret = user, secret
		req.Auth = &a
		if ep := p.Config["source_endpoint"]; ep != "" {
			u, _ := url.Parse(ep)
			req.S3Endpoint, req.S3Insecure = u.Host, u.Scheme == "http"
		}
	}
	_, err := s.Installer.Install(ctx, req)
	return err
}

// CheckS3 lists buckets as a connection test. Any S3-compatible service
// (AWS, MinIO, Garage, Dell ECS...) answers it.
func CheckS3(ctx context.Context, endpoint, region, access, secret string, pathStyle bool) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	lookup := minio.BucketLookupPath
	if !pathStyle {
		lookup = minio.BucketLookupDNS
	}
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(access, secret, ""),
		Secure: u.Scheme == "https", Region: region, BucketLookup: lookup})
	if err != nil {
		return err
	}
	if _, err := c.ListBuckets(ctx); err != nil {
		var er minio.ErrorResponse
		if errors.As(err, &er) && er.Code == "AccessDenied" {
			return nil // reachable and credentials accepted, just not allowed to list
		}
		return err
	}
	return nil
}
