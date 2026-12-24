// Package paas manages the platform services attached to a context. A
// Kubernetes cluster is only ever connected, never created. An S3 service is
// either connected or installed (Garage) into one of the context's clusters.
package paas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/ninoamine/shirimiri/internal/credbox"
	"github.com/ninoamine/shirimiri/internal/store"
)

const (
	TypeKubernetes = "kubernetes"

	MethodKubeconfig = "kubeconfig" // a pasted kubeconfig
	MethodToken      = "token"      // API URL + bearer token + CA certificate

	StatusConnected   = "connected"
	StatusUnreachable = "unreachable"
	StatusInstalling  = "installing"
	StatusInstalled   = "installed"
	StatusFailed      = "failed"

	maxKubeconfig = 64 << 10
)

var (
	ErrInvalid = errors.New("invalid")
	nameRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
)

// Checker connects to a cluster and returns its version. It is a field so
// tests can replace the network call.
type Checker func(ctx context.Context, cfg *rest.Config) (string, error)

// Service is safe for concurrent use.
type Service struct {
	Store store.Store
	Box   *credbox.Box // nil: credentials cannot be stored
	Check Checker
	// S3 services
	CheckS3   S3Checker
	Dial      BucketDialer // buckets
	Now       func() time.Time
	Installer Installer
	Logf      func(string, ...any)
	Sync      bool // run installs in the caller's goroutine (tests)
}

func New(s store.Store, box *credbox.Box, inst Installer) *Service {
	return &Service{Store: s, Box: box, Check: CheckKube, CheckS3: CheckS3, Dial: DialBuckets, Installer: inst}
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
	Type    string

	// S3 (Type "s3")
	Mode         string // connect | install
	Endpoint     string // connect: URL of the S3 service
	Region       string
	Access       string
	SecretKey    string
	PathStyle    string // "", "path" or "virtual"
	Cluster      string // install: name of a Kubernetes PaaS of this context
	SourceKind   string // install: oci | git | s3
	SourceURL    string
	SourceEP     string // only for an s3 source
	CredUser     string
	CredSecret   string
	Values       string // install: chart values, YAML
	SecretValues string // install: lines of path=value, stored encrypted

	// Kubernetes
	Method     string // kubeconfig | token
	Kubeconfig string // pasted kubeconfig
	KubeCtx    string // context inside the kubeconfig; empty: its current one
	Server     string // API URL: required for "token", an override for "kubeconfig"
	Token      string
	CA         string // PEM; empty: the system roots
}

func invalid(f string, a ...any) error {
	return fmt.Errorf("%w: "+f, append([]any{ErrInvalid}, a...)...)
}

// secretBlob is what gets encrypted. The CA certificate is public but is kept
// here so a stored configuration is one unit.
type secretBlob struct {
	Secret       string            `json:"secret,omitempty"`        // S3 secret key (connect) or chart source credential (install)
	SecretValues map[string]string `json:"secret_values,omitempty"` // install: chart values that are secret, by dotted path
	S3Secret     string            `json:"s3_secret,omitempty"`     // install: secret key of the installed service, entered by hand
	Kubeconfig   string            `json:"kubeconfig,omitempty"`
	Token        string            `json:"token,omitempty"`
	CA           string            `json:"ca,omitempty"`
}

func aad(ctxName, name string) string { return strings.ToLower(ctxName) + "/" + strings.ToLower(name) }

func (s *Service) seal(ctxName, name string, b secretBlob) ([]byte, error) {
	raw, _ := json.Marshal(b)
	out, err := s.Box.Seal(raw, aad(ctxName, name))
	if err != nil {
		return nil, invalid("%v", err)
	}
	return out, nil
}

func (s *Service) open(p *store.Paas) (secretBlob, error) {
	var b secretBlob
	raw, err := s.Box.Open(p.Secret, aad(p.Context, p.Name))
	if err != nil {
		return b, err
	}
	return b, json.Unmarshal(raw, &b)
}

func parseServer(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
		return nil, invalid("the API server must be an https URL such as https://kubernetes.docker.internal:6443 (no path, no credentials)")
	}
	return u, nil
}

// IsLoopback reports whether a server URL points at the machine the app itself
// runs on, which is never the user's cluster when the app runs in a container.
func IsLoopback(server string) bool {
	u, err := url.Parse(server)
	if err != nil {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// kubeConfig turns a stored/typed configuration into a client config. It
// refuses anything that would make the server read local files or run local
// programs, because the kubeconfig comes from a form.
func kubeConfig(method, kubeconfig, kubeCtx, server, token, ca string) (*rest.Config, string, error) {
	var cfg *rest.Config
	switch method {
	case MethodKubeconfig:
		if len(kubeconfig) > maxKubeconfig {
			return nil, "", invalid("the kubeconfig is too large")
		}
		raw, err := clientcmd.Load([]byte(kubeconfig))
		if err != nil || len(raw.Clusters) == 0 {
			return nil, "", invalid("this is not a valid kubeconfig (YAML with clusters, users and contexts)")
		}
		if kubeCtx == "" {
			kubeCtx = raw.CurrentContext
		}
		c, ok := raw.Contexts[kubeCtx]
		if !ok {
			return nil, "", invalid("the kubeconfig has no context %q", kubeCtx)
		}
		cl, u := raw.Clusters[c.Cluster], raw.AuthInfos[c.AuthInfo]
		if cl == nil || u == nil {
			return nil, "", invalid("context %q points at a missing cluster or user", kubeCtx)
		}
		if cl.CertificateAuthority != "" || u.ClientCertificate != "" || u.ClientKey != "" || u.TokenFile != "" {
			return nil, "", invalid("this kubeconfig refers to files on your machine; paste it with the certificates inlined: kubectl config view --raw --minify --flatten")
		}
		if u.Exec != nil || u.AuthProvider != nil || u.Impersonate != "" || u.Username != "" || u.Password != "" {
			return nil, "", invalid("this kubeconfig needs a helper program or a login plugin, which the server does not run; use a service account token instead")
		}
		if cl.InsecureSkipTLSVerify {
			return nil, "", invalid("insecure-skip-tls-verify is not accepted; the server certificate must be verified")
		}
		ov := &clientcmd.ConfigOverrides{CurrentContext: kubeCtx}
		if strings.TrimSpace(server) != "" {
			u, err := parseServer(server)
			if err != nil {
				return nil, "", err
			}
			ov.ClusterInfo = clientcmdapi.Cluster{Server: u.Scheme + "://" + u.Host}
		}
		cfg, err = clientcmd.NewDefaultClientConfig(*raw, ov).ClientConfig()
		if err != nil {
			return nil, "", invalid("%v", err)
		}
	case MethodToken:
		u, err := parseServer(server)
		if err != nil {
			return nil, "", err
		}
		if strings.TrimSpace(token) == "" {
			return nil, "", invalid("the token is required")
		}
		cfg = &rest.Config{Host: u.Scheme + "://" + u.Host, BearerToken: strings.TrimSpace(token)}
		if strings.TrimSpace(ca) != "" {
			cfg.TLSClientConfig.CAData = []byte(ca)
		}
	default:
		return nil, "", invalid("choose how to connect: a kubeconfig, or an API URL with a token")
	}
	cfg.Timeout = 10 * time.Second
	return cfg, kubeCtx, nil
}

func (s *Service) buildKube(in Input, old *store.Paas) (store.Paas, *rest.Config, error) {
	p := store.Paas{Context: in.Context, Name: strings.ToLower(strings.TrimSpace(in.Name)), Type: TypeKubernetes, Config: map[string]string{}}
	if old != nil {
		p.Name = old.Name
	}
	if !nameRe.MatchString(p.Name) {
		return p, nil, invalid("the name must be 1 to 40 lowercase letters, digits or dashes, starting and ending with a letter or digit")
	}
	blob := secretBlob{Kubeconfig: in.Kubeconfig, Token: in.Token, CA: in.CA}
	if old != nil && in.Kubeconfig == "" && in.Token == "" { // blank keeps what is stored
		prev, err := s.open(old)
		if err != nil {
			return p, nil, invalid("%v", err)
		}
		blob.Kubeconfig, blob.Token = prev.Kubeconfig, prev.Token
		if in.CA == "" {
			blob.CA = prev.CA
		}
	}
	cfg, kctx, err := kubeConfig(in.Method, blob.Kubeconfig, in.KubeCtx, in.Server, blob.Token, blob.CA)
	if err != nil {
		return p, nil, err
	}
	p.Config = map[string]string{"method": in.Method, "server": cfg.Host, "kube_context": kctx, "server_override": strings.TrimSpace(in.Server)}
	if p.Secret, err = s.seal(in.Context, p.Name, blob); err != nil {
		return p, nil, err
	}
	return p, cfg, nil
}

func (s *Service) List(ctx context.Context, contextName string) ([]store.Paas, error) {
	return s.Store.ListPaas(ctx, contextName)
}

func (s *Service) Get(ctx context.Context, contextName, typ, name string) (*store.Paas, error) {
	return s.Store.GetPaas(ctx, contextName, typ, name)
}

// Create validates, tests the connection and saves. A cluster that cannot be
// reached is still saved, with the reason as its status message.
func (s *Service) Create(ctx context.Context, in Input) error {
	switch in.Type {
	case TypeS3:
		return s.createS3(ctx, in)
	case "", TypeKubernetes:
	default:
		return invalid("choose Kubernetes or S3")
	}
	p, cfg, err := s.buildKube(in, nil)
	if err != nil {
		return err
	}
	p.Status, p.Message = s.probe(ctx, cfg)
	return s.Store.CreatePaas(ctx, p)
}

// Update edits a cluster. Blank kubeconfig and token keep the stored ones.
func (s *Service) Update(ctx context.Context, in Input) error {
	if in.Type == "" {
		in.Type = TypeKubernetes
	}
	old, err := s.Store.GetPaas(ctx, in.Context, in.Type, in.Name)
	if err != nil {
		return err
	}
	if old.Type == TypeS3 {
		return s.updateS3(ctx, in, old)
	}
	in.Method = old.Config["method"] // the way of connecting cannot change; add a new PaaS for that
	p, cfg, err := s.buildKube(in, old)
	if err != nil {
		return err
	}
	p.Status, p.Message = s.probe(ctx, cfg)
	return s.Store.UpdatePaas(ctx, p)
}

// Delete removes a PaaS. A cluster is only forgotten (never touched), and not
// while a service is installed on it. An installed S3 is uninstalled first;
// with force the record goes even when that fails, and the cluster is left alone.
func (s *Service) Delete(ctx context.Context, contextName, typ, name string, force bool) error {
	p, err := s.Store.GetPaas(ctx, contextName, typ, name)
	if err != nil {
		return err
	}
	switch {
	case p.Type == TypeKubernetes:
		all, err := s.Store.ListPaas(ctx, contextName)
		if err != nil {
			return err
		}
		var users []string
		for _, o := range all {
			if o.Type == TypeS3 && o.Config["mode"] == Install && strings.EqualFold(o.Config["cluster"], p.Name) {
				users = append(users, o.Name)
			}
		}
		if len(users) > 0 {
			return invalid("%s still hosts %s; delete those first (the cluster would otherwise be left with services nobody can remove)", p.Name, strings.Join(users, ", "))
		}
	case p.Type == TypeS3 && p.Config["mode"] == Install:
		if err := s.uninstallS3(ctx, p, force); err != nil {
			return err
		}
	}
	return s.Store.DeletePaas(ctx, contextName, p.Type, p.Name)
}

// Config returns the client configuration of a stored cluster, for the
// features that deploy to it.
func (s *Service) Config(ctx context.Context, contextName, name string) (*rest.Config, error) {
	p, err := s.Store.GetPaas(ctx, contextName, TypeKubernetes, name)
	if err != nil {
		return nil, err
	}
	b, err := s.open(p)
	if err != nil {
		return nil, err
	}
	cfg, _, err := kubeConfig(p.Config["method"], b.Kubeconfig, p.Config["kube_context"], p.Config["server_override"], b.Token, b.CA)
	return cfg, err
}

func (s *Service) probe(ctx context.Context, cfg *rest.Config) (status, msg string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	v, err := s.Check(ctx, cfg)
	if err != nil {
		return StatusUnreachable, explain(cfg.Host, err)
	}
	return StatusConnected, v
}

// explain turns a connection error into something that says what to change.
func explain(server string, err error) string {
	msg := err.Error()
	if IsLoopback(server) {
		return fmt.Sprintf("%s is this application's own address, not your cluster's. When the app runs in Docker, give the address the container can reach in \"API server address\" (Docker Desktop: https://kubernetes.docker.internal:6443). Details: %s", server, msg)
	}
	if strings.Contains(msg, "x509") {
		return "the server certificate is not valid for " + server + ": " + msg + ". Use an address the certificate covers, or provide the cluster CA."
	}
	return msg
}

// CheckKube asks the API server for its version.
func CheckKube(ctx context.Context, cfg *rest.Config) (string, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return "", err
	}
	type result struct {
		v   string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := dc.ServerVersion()
		if err != nil {
			ch <- result{err: err}
			return
		}
		ch <- result{v: "Kubernetes " + v.GitVersion}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
