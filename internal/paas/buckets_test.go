package paas

import (
	"bytes"
	"context"
	"errors"
	"github.com/ninoamine/shirimiri/internal/engine"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

type fakeS3 struct {
	buckets map[string]map[string]time.Time // bucket -> key -> modified
}

func (f *fakeS3) ListBuckets(context.Context) ([]Bucket, error) {
	var out []Bucket
	for n := range f.buckets {
		out = append(out, Bucket{Name: n})
	}
	return out, nil
}
func (f *fakeS3) MakeBucket(_ context.Context, n string) error {
	if _, ok := f.buckets[n]; ok {
		return errors.New("BucketAlreadyOwnedByYou")
	}
	f.buckets[n] = map[string]time.Time{}
	return nil
}
func (f *fakeS3) RemoveBucket(_ context.Context, n string) error { delete(f.buckets, n); return nil }
func (f *fakeS3) Objects(_ context.Context, b, prefix string, limit int) ([]Object, error) {
	var out []Object
	for k, m := range f.buckets[b] {
		if strings.HasPrefix(k, prefix) {
			if len(out) >= limit {
				return out, errors.New("more than limit objects")
			}
			out = append(out, Object{Key: k, Modified: m})
		}
	}
	return out, nil
}
func (f *fakeS3) RemoveObjects(_ context.Context, b string, keys []string) error {
	for _, k := range keys {
		delete(f.buckets[b], k)
	}
	return nil
}

func bucketSvc(t *testing.T) (*Service, *fakeS3) {
	s, _, _ := newS3Svc(t)
	f := &fakeS3{buckets: map[string]map[string]time.Time{}}
	s.Dial = func(string, string, string, string, bool) (BucketClient, error) { return f, nil }
	if err := s.Create(context.Background(), Input{Context: "dev", Name: "s", Type: TypeS3, Mode: Connect,
		Endpoint: "https://s3.example.com", Access: "a", SecretKey: "b"}); err != nil {
		t.Fatal(err)
	}
	return s, f
}

func TestBucketAddDeleteRefusesNonEmpty(t *testing.T) {
	s, f := bucketSvc(t)
	ctx := context.Background()
	if err := s.CreateBucket(ctx, "dev", "s", "Bad_Name"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad name: %v", err)
	}
	if err := s.CreateBucket(ctx, "dev", "s", "logs"); err != nil {
		t.Fatal(err)
	}
	f.buckets["logs"]["a/b"] = time.Now()
	if err := s.DeleteBucket(ctx, "dev", "s", "logs"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("non-empty: %v", err)
	}
	delete(f.buckets["logs"], "a/b")
	if err := s.DeleteBucket(ctx, "dev", "s", "logs"); err != nil || len(f.buckets) != 0 {
		t.Fatalf("empty: %v %v", err, f.buckets)
	}
}

func TestCleanDeletesOldMatchingFoldersOnly(t *testing.T) {
	s, f := bucketSvc(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	old, fresh := now.AddDate(0, 0, -40), now.AddDate(0, 0, -2)
	f.buckets["bkt"] = map[string]time.Time{
		"pr-1/a": old, "pr-1/b": old, // old, matches
		"pr-2/a": old, "pr-2/b": fresh, // one fresh object keeps the folder
		"main/a":   old, // old but does not match
		"prod-x/a": old,
		"top.txt":  old, // not in a folder
	}
	if err := s.AddRule(ctx, "dev", "s", CleanRule{Bucket: "bkt", Pattern: "pr-[0-9]+", OlderThanMin: 30 * 1440}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRule(ctx, "dev", "s", CleanRule{Bucket: "bkt", Pattern: "(", OlderThanMin: 30 * 1440}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad regex: %v", err)
	}
	rules, _ := s.Rules(ctx, "dev", "s", "bkt")
	fs, err := s.Clean(ctx, "dev", "s", rules[0].ID, true)
	if err != nil || len(fs) != 2 || fs[0].Name != "pr-1" || !fs[0].Delete || fs[0].Objects != 2 || fs[1].Name != "pr-2" || fs[1].Delete || len(f.buckets["bkt"]) != 7 {
		t.Fatalf("preview %v %v (%d left)", fs, err, len(f.buckets["bkt"]))
	}
	if _, err := s.Clean(ctx, "dev", "s", rules[0].ID, false); err != nil {
		t.Fatal(err)
	}
	var left []string
	for k := range f.buckets["bkt"] {
		left = append(left, k)
	}
	sort.Strings(left)
	if strings.Join(left, ",") != "main/a,pr-2/a,pr-2/b,prod-x/a,top.txt" {
		t.Fatalf("left %v", left)
	}
	// editing the service keeps the rules
	if err := s.Update(ctx, Input{Context: "dev", Name: "s", Type: TypeS3, Endpoint: "https://s3.example.com", Access: "a"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Rules(ctx, "dev", "s", "bkt"); len(r) != 1 {
		t.Fatalf("rules lost: %v", r)
	}
	if err := s.DeleteRule(ctx, "dev", "s", rules[0].ID); err != nil {
		t.Fatal(err)
	}
}

func TestBucketsOnInstalledNeedAccessKey(t *testing.T) {
	s, _, _ := newS3Svc(t)
	f := &fakeS3{buckets: map[string]map[string]time.Time{}}
	s.Dial = func(_, _, ak, sk string, _ bool) (BucketClient, error) {
		if ak != "GK1" || sk != "sek" {
			return nil, errors.New("wrong key " + ak + sk)
		}
		return f, nil
	}
	addCluster(t, s, "k")
	ctx := context.Background()
	in := Input{Context: "dev", Name: "g", Type: TypeS3, Mode: Install, Cluster: "k", SourceKind: "git", SourceURL: DefaultGarageChart}
	if err := s.Create(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListBuckets(ctx, "dev", "g"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no key yet: %v", err)
	}
	if err := s.Create(ctx, Input{Context: "dev", Name: "h", Type: TypeS3, Mode: Install, Cluster: "k", SourceKind: "git", SourceURL: DefaultGarageChart}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListBuckets(ctx, "dev", "h"); err == nil || !strings.Contains(err.Error(), "endpoint, access key, secret key") {
		t.Fatalf("should name what is missing: %v", err)
	}
	half := in
	half.Endpoint, half.Access = "http://garage.shirimiri-dev:3900", "GK1"
	if err := s.Update(ctx, half); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "missing: secret key") {
		t.Fatalf("endpoint and access key without secret: %v", err)
	}
	half.Endpoint, half.Access, half.SecretKey = "", "", "sek"
	if err := s.Update(ctx, half); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "endpoint, access key") {
		t.Fatalf("secret alone: %v", err)
	}
	in.Endpoint, in.Access, in.SecretKey = "http://garage.shirimiri-dev:3900", "GK1", "sek"
	if err := s.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListBuckets(ctx, "dev", "g"); err != nil {
		t.Fatal(err)
	}
}

func TestInstallValuesAndSecretValues(t *testing.T) {
	s, db, f := newS3Svc(t)
	addCluster(t, s, "k")
	ctx := context.Background()
	var plain, secrets string
	f.onInstall = func(r engine.Request) {
		for _, v := range r.Values {
			b, _ := os.ReadFile(v)
			if strings.HasSuffix(v, "values.yaml") {
				plain = string(b)
			} else {
				secrets = string(b)
			}
		}
	}
	in := Input{Context: "dev", Name: "g", Type: TypeS3, Mode: Install, Cluster: "k", SourceKind: "git", SourceURL: DefaultGarageChart,
		Values: "garage:\n  replicationFactor: 1", SecretValues: "garage.key=sup3rs3cret\nother=zzzz"}
	if err := s.Create(ctx, in); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plain, "replicationFactor") || !strings.Contains(secrets, "sup3rs3cret") || !strings.Contains(secrets, "key:") {
		t.Fatalf("plain %q secrets %q", plain, secrets)
	}
	p, _ := db.GetPaas(ctx, "dev", TypeS3, "g")
	if bytes.Contains(p.Secret, []byte("sup3rs3cret")) || p.Config["secret_value_paths"] != "garage.key,other" {
		t.Fatalf("stored badly: %v", p.Config)
	}
	for _, v := range p.Config {
		if strings.Contains(v, "sup3rs3cret") {
			t.Fatal("secret in config")
		}
	}
	if files, _ := filepath.Glob(os.TempDir() + "/shirimiri-values-*"); len(files) != 0 {
		t.Fatalf("temp files left: %v", files)
	}
	// edit: keep the others, remove one, change values; an error does not leak the secret
	in.Values, in.SecretValues = "garage:\n  replicationFactor: 3", "other="
	f.err = errors.New("render failed near sup3rs3cret")
	if err := s.Update(ctx, in); err != nil {
		t.Fatal(err)
	}
	p, _ = db.GetPaas(ctx, "dev", TypeS3, "g")
	if p.Config["secret_value_paths"] != "garage.key" || strings.Contains(p.Message, "sup3rs3cret") || !strings.Contains(p.Message, "***") {
		t.Fatalf("after edit: %v %q", p.Config, p.Message)
	}
	in.Values = "a: [b"
	if err := s.Update(ctx, in); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad yaml: %v", err)
	}
}

func TestRuleAges(t *testing.T) {
	if got := (CleanRule{OlderThanDays: 2}).AgeText(); got != "2 days" {
		t.Fatalf("legacy days rule: %q", got)
	}
	for min, want := range map[int]string{1: "1 minute", 90: "90 minutes", 120: "2 hours", 1440: "1 day"} {
		if got := (CleanRule{OlderThanMin: min}).AgeText(); got != want {
			t.Fatalf("%d: %q", min, got)
		}
	}
	s, _ := bucketSvc(t)
	err := s.AddRule(context.Background(), "dev", "s", CleanRule{Bucket: "bkt", Prefix: "pr-[0-9]+", Pattern: "x", OlderThanMin: 5})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "not a regular expression") {
		t.Fatalf("regex in prefix: %v", err)
	}
	// a rule saved before minutes existed still cleans by its days
	_, f := bucketSvc(t)
	_ = f
	objs := []Object{{Key: "pr-1/a", Modified: time.Now().Add(-49 * time.Hour)}}
	fs, _, _ := plan(objs, CleanRule{Pattern: "pr-1", OlderThanDays: 2}, time.Now())
	if len(fs) != 1 || !fs[0].Delete {
		t.Fatalf("legacy: %v", fs)
	}
}
