package paas

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"sigs.k8s.io/yaml"

	"github.com/ninoamine/shirimiri/internal/apply"
	"github.com/ninoamine/shirimiri/internal/engine"
	"github.com/ninoamine/shirimiri/internal/source"
	"github.com/ninoamine/shirimiri/internal/store"
)

const (
	TypeS3  = "s3"
	Connect = "connect"
	Install = "install"

	NamespacePrefix = "shirimiri-"

	// DefaultGarageChart is the official Garage chart, pinned to a release tag
	// (the repository's default branch is not "main").
	DefaultGarageChart = "git+https://git.deuxfleurs.fr/Deuxfleurs/garage.git?ref=v2.6.0&path=script/helm/garage"
)

// Installer is the part of engine.Engine this package needs.
type Installer interface {
	Install(ctx context.Context, r engine.Request) (*engine.Result, error)
	Uninstall(ctx context.Context, release, namespace string, dryRun bool) (*engine.Result, error)
}

// S3Checker verifies a connection to an S3 service. It is a field so tests can
// replace the network call.
type S3Checker func(ctx context.Context, endpoint, region, access, secret string, pathStyle bool) error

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
	return nil
}

// clusterFor returns the stored Kubernetes PaaS an install goes to.
func (s *Service) clusterFor(ctx context.Context, contextName, name string) (*store.Paas, error) {
	if strings.TrimSpace(name) == "" {
		return nil, invalid("choose the Kubernetes cluster to install on; add one first if this context has none")
	}
	c, err := s.Store.GetPaas(ctx, contextName, TypeKubernetes, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, invalid("%q is not a Kubernetes PaaS of this context", name)
	}
	return c, err
}

func (s *Service) buildS3(ctx context.Context, in Input, old *store.Paas) (p store.Paas, secret string, err error) {
	p = store.Paas{Context: in.Context, Name: strings.ToLower(strings.TrimSpace(in.Name)), Type: TypeS3, Config: map[string]string{"mode": in.Mode}}
	if old != nil {
		p.Name, p.Config["mode"] = old.Name, old.Config["mode"]
	}
	if !nameRe.MatchString(p.Name) {
		return p, "", invalid("the name must be 1 to 40 lowercase letters, digits or dashes, starting and ending with a letter or digit")
	}
	switch p.Config["mode"] {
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
		p.Config["endpoint"], p.Config["region"] = u.Scheme+"://"+u.Host, strings.TrimSpace(in.Region)
		p.Config["access_key"], p.Config["addressing"] = strings.TrimSpace(in.Access), in.PathStyle
		secret = in.SecretKey
		if secret == "" && old == nil {
			return p, "", invalid("the secret key is required")
		}
	case Install:
		if err := validateSource(in.SourceKind, strings.TrimSpace(in.SourceURL)); err != nil {
			return p, "", err
		}
		p.Config["source_kind"], p.Config["source_url"] = in.SourceKind, strings.TrimSpace(in.SourceURL)
		p.Config["cred_user"] = strings.TrimSpace(in.CredUser)
		if in.SourceKind == "s3" && strings.TrimSpace(in.SourceEP) != "" {
			u, err := parseEndpoint(in.SourceEP)
			if err != nil {
				return p, "", err
			}
			p.Config["source_endpoint"] = u.Scheme + "://" + u.Host
		}
		secret = in.CredSecret
		user := p.Config["cred_user"]
		if in.SourceKind != "git" && (user != "" || secret != "") && (user == "" || (secret == "" && old == nil)) {
			return p, "", invalid("give both the user (access key) and the secret, or leave both empty")
		}
		vals := strings.TrimSpace(in.Values)
		if len(vals) > maxValues {
			return p, "", invalid("the chart values are too large")
		}
		var parsed map[string]any
		if err := yaml.Unmarshal([]byte(vals), &parsed); err != nil {
			return p, "", invalid("the chart values are not valid YAML: %v", err)
		}
		p.Config["values"] = vals
		cname := in.Cluster
		if old != nil {
			cname = old.Config["cluster"] // moving to another cluster means deleting and adding again
		}
		cl, err := s.clusterFor(ctx, in.Context, cname)
		if err != nil {
			return p, "", err
		}
		ns, err := Namespace(in.Context)
		if err != nil {
			return p, "", err
		}
		p.Config["cluster"], p.Config["namespace"], p.Config["release"] = cl.Name, ns, "garage-"+p.Name
		// How to reach the installed service and the key to manage its buckets
		// with. ShiriMiri does not create the key; it is made once in Garage.
		if strings.TrimSpace(in.Endpoint) != "" {
			u, err := parseEndpoint(in.Endpoint)
			if err != nil {
				return p, "", err
			}
			p.Config["endpoint"] = u.Scheme + "://" + u.Host
		}
		p.Config["region"], p.Config["access_key"] = strings.TrimSpace(in.Region), strings.TrimSpace(in.Access)
		p.Config["addressing"] = in.PathStyle
		if old != nil && p.Config["endpoint"] == "" {
			p.Config["endpoint"] = old.Config["endpoint"]
		}
	default:
		return p, "", invalid("choose whether to connect to an existing S3 service or install one")
	}
	blob := secretBlob{Secret: secret}
	if p.Config["mode"] == Install {
		blob.S3Secret = in.SecretKey
		if blob.SecretValues, err = parseSecretValues(in.SecretValues); err != nil {
			return p, "", err
		}
		if old != nil && len(old.Secret) > 0 {
			if prev, err := s.open(old); err == nil {
				for k, v := range prev.SecretValues { // paths not mentioned are kept
					if _, ok := blob.SecretValues[k]; !ok {
						blob.SecretValues[k] = v
					}
				}
			}
		}
		for k, v := range blob.SecretValues {
			if v == "" { // "path=" removes it
				delete(blob.SecretValues, k)
			}
		}
		paths := make([]string, 0, len(blob.SecretValues))
		for k := range blob.SecretValues {
			paths = append(paths, k)
		}
		sort.Strings(paths)
		p.Config["secret_value_paths"] = strings.Join(paths, ",")
		if old != nil && (secret == "" || in.SecretKey == "") && len(old.Secret) > 0 { // blank keeps what is stored
			prev, err := s.open(old)
			if err != nil {
				return p, "", invalid("%v", err)
			}
			if secret == "" {
				blob.Secret, secret = prev.Secret, prev.Secret
			}
			if in.SecretKey == "" {
				blob.S3Secret = prev.S3Secret
			}
		}
		// Either all of endpoint, access key and secret key are given, or none.
		var have, missing []string
		for _, f := range []struct{ name, v string }{{"endpoint", p.Config["endpoint"]}, {"access key", p.Config["access_key"]}, {"secret key", blob.S3Secret}} {
			if f.v != "" {
				have = append(have, f.name)
			} else {
				missing = append(missing, f.name)
			}
		}
		if len(have) > 0 && len(missing) > 0 {
			return p, "", invalid("to manage buckets this service needs its endpoint, access key and secret key together; still missing: %s (leave all three empty to skip)", strings.Join(missing, ", "))
		}
		if blob.S3Secret != "" {
			p.Config["s3_secret_set"] = "1"
		}
		if blob.Secret == "" && blob.S3Secret == "" && len(blob.SecretValues) == 0 {
			return p, secret, nil
		}
		p.Secret, err = s.seal(in.Context, p.Name, blob)
		return p, secret, err
	}
	if old != nil && secret == "" { // blank keeps the stored secret
		p.Secret = old.Secret
		return p, "", nil
	}
	if secret == "" {
		return p, "", nil
	}
	p.Secret, err = s.seal(in.Context, p.Name, blob)
	return p, secret, err
}

func (s *Service) createS3(ctx context.Context, in Input) error {
	p, secret, err := s.buildS3(ctx, in, nil)
	if err != nil {
		return err
	}
	if p.Config["mode"] == Connect {
		p.Status, p.Message = s.probeS3(ctx, p, secret)
	} else {
		p.Status = StatusInstalling
	}
	if err := s.Store.CreatePaas(ctx, p); err != nil {
		return err
	}
	if p.Config["mode"] == Install {
		s.startInstall(p, secret, false)
	}
	return nil
}

func (s *Service) updateS3(ctx context.Context, in Input, old *store.Paas) error {
	if old.Status == StatusInstalling {
		return invalid("this service is being installed; wait for it to finish")
	}
	in.Name = old.Name
	p, secret, err := s.buildS3(ctx, in, old)
	if err != nil {
		return err
	}
	if secret == "" && p.Config["mode"] == Connect { // blank: keep the stored one
		b, err := s.open(old)
		if err != nil && len(old.Secret) > 0 {
			return invalid("%v", err)
		}
		secret = b.Secret
	}
	if v := old.Config[cleanRulesKey]; v != "" { // the cleaning rules are not part of the form
		p.Config[cleanRulesKey] = v
	}
	if p.Config["mode"] == Connect {
		p.Status, p.Message = s.probeS3(ctx, p, secret)
		return s.Store.UpdatePaas(ctx, p)
	}
	p.Status, p.Message = StatusInstalling, ""
	if err := s.Store.UpdatePaas(ctx, p); err != nil {
		return err
	}
	s.startInstall(p, secret, true)
	return nil
}

func (s *Service) uninstallS3(ctx context.Context, p *store.Paas, force bool) error {
	if p.Status == StatusInstalling && !force {
		return invalid("this service is being installed; wait for it to finish")
	}
	if force {
		return nil // remove the record only; whatever is in the cluster stays there
	}
	if s.Installer == nil {
		return errors.New("no Kubernetes installer configured")
	}
	cfg, err := s.Config(ctx, p.Context, p.Config["cluster"])
	if err == nil {
		_, err = s.Installer.Uninstall(apply.WithConfig(ctx, cfg), p.Config["release"], p.Config["namespace"], false)
	}
	if err != nil && !strings.Contains(err.Error(), "not found") {
		p.Status, p.Message = StatusFailed, "uninstall failed: "+err.Error()
		_ = s.Store.UpdatePaas(ctx, *p)
		return fmt.Errorf("uninstall %s: %w", p.Config["release"], err)
	}
	return nil
}

// Recover marks installs that a restart interrupted as failed.
func (s *Service) Recover(ctx context.Context) error { return s.Store.InterruptedPaas(ctx) }

func (s *Service) probeS3(ctx context.Context, p store.Paas, secret string) (status, msg string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := s.CheckS3(ctx, p.Config["endpoint"], p.Config["region"], p.Config["access_key"], secret, p.Config["addressing"] != "virtual")
	if err != nil {
		return StatusUnreachable, err.Error()
	}
	return StatusConnected, ""
}

func (s *Service) startInstall(p store.Paas, secret string, force bool) {
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		status, msg := StatusInstalled, ""
		if err := s.install(ctx, p, secret, force); err != nil {
			status, msg = StatusFailed, s.scrub(p, err.Error())
			s.logf("paas %s/%s install: %s", p.Context, p.Name, msg)
		}
		cur, err := s.Store.GetPaas(ctx, p.Context, p.Type, p.Name)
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

func (s *Service) install(ctx context.Context, p store.Paas, secret string, force bool) error {
	if s.Installer == nil {
		return errors.New("no Kubernetes installer configured")
	}
	cfg, err := s.Config(ctx, p.Context, p.Config["cluster"])
	if err != nil {
		return fmt.Errorf("cluster %s: %w", p.Config["cluster"], err)
	}
	req := engine.Request{Release: p.Config["release"], Chart: p.Config["source_url"], Namespace: p.Config["namespace"],
		CreateNamespace: true, Force: force, Refresh: force, Cluster: cfg,
		Set: []string{"garage.singleNode=true"}} // Garage then lays out its storage itself
	files, cleanup, err := s.valueFiles(p)
	if err != nil {
		return err
	}
	defer cleanup()
	req.Values = files
	user := p.Config["cred_user"]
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
	_, err = s.Installer.Install(ctx, req)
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

const maxValues = 16 << 10

var valuePathRe = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// parseSecretValues reads lines of path=value. An empty value removes the path.
func parseSecretValues(raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		path, val, ok := strings.Cut(line, "=")
		path = strings.TrimSpace(path)
		if !ok || !valuePathRe.MatchString(path) {
			return nil, invalid("a secret value is written path=value, for example garage.key=abc (the path is not echoed back here, it may hold what you typed)")
		}
		out[path] = val
		if len(out) > 50 {
			return nil, invalid("at most 50 secret values")
		}
	}
	return out, nil
}

// valueFiles writes the plain values and then the secret ones (which win) to
// private temporary files for the installer, and returns how to remove them.
func (s *Service) valueFiles(p store.Paas) ([]string, func(), error) {
	dir, err := os.MkdirTemp("", "shirimiri-values-")
	if err != nil {
		return nil, func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	var files []string
	write := func(name string, data []byte) error {
		f := filepath.Join(dir, name)
		files = append(files, f)
		return os.WriteFile(f, data, 0o600)
	}
	if v := strings.TrimSpace(p.Config["values"]); v != "" {
		if err := write("values.yaml", []byte(v)); err != nil {
			cleanup()
			return nil, func() {}, err
		}
	}
	if len(p.Secret) > 0 {
		b, err := s.open(&p)
		if err != nil {
			cleanup()
			return nil, func() {}, err
		}
		if len(b.SecretValues) > 0 {
			tree := map[string]any{}
			for path, val := range b.SecretValues {
				node := tree
				parts := strings.Split(path, ".")
				for _, k := range parts[:len(parts)-1] {
					next, ok := node[k].(map[string]any)
					if !ok {
						next = map[string]any{}
						node[k] = next
					}
					node = next
				}
				node[parts[len(parts)-1]] = val
			}
			raw, _ := yaml.Marshal(tree)
			if err := write("secrets.yaml", raw); err != nil {
				cleanup()
				return nil, func() {}, err
			}
		}
	}
	return files, cleanup, nil
}

// scrub removes stored secret values from a message before it is kept or shown.
func (s *Service) scrub(p store.Paas, msg string) string {
	if len(p.Secret) == 0 {
		return msg
	}
	b, err := s.open(&p)
	if err != nil {
		return msg
	}
	for _, v := range b.SecretValues {
		if len(v) >= 3 {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	for _, v := range []string{b.Secret, b.S3Secret} {
		if len(v) >= 3 {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	return msg
}
