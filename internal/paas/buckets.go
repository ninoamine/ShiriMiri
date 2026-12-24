package paas

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/ninoamine/shirimiri/internal/store"
)

const (
	cleanRulesKey = "clean_rules"
	maxRules      = 50
	maxScan       = 200000 // objects looked at per rule and run
)

var bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// Bucket is one bucket of an S3 service.
type Bucket struct {
	Name    string
	Created time.Time
}

// Object is what cleaning needs to know about a stored object.
type Object struct {
	Key      string
	Modified time.Time
}

// BucketClient is the part of an S3 client this package uses. It is an
// interface so tests can replace the network.
type BucketClient interface {
	ListBuckets(ctx context.Context) ([]Bucket, error)
	MakeBucket(ctx context.Context, name string) error
	RemoveBucket(ctx context.Context, name string) error
	// Objects lists every object under prefix, recursively, stopping after limit.
	Objects(ctx context.Context, bucket, prefix string, limit int) ([]Object, error)
	RemoveObjects(ctx context.Context, bucket string, keys []string) error
}

// BucketDialer builds a client from the connection settings.
type BucketDialer func(endpoint, region, access, secret string, pathStyle bool) (BucketClient, error)

type minioClient struct{ c *minio.Client }

// DialBuckets is the real BucketDialer, for any S3-compatible service.
func DialBuckets(endpoint, region, access, secret string, pathStyle bool) (BucketClient, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	lookup := minio.BucketLookupPath
	if !pathStyle {
		lookup = minio.BucketLookupDNS
	}
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(access, secret, ""),
		Secure: u.Scheme == "https", Region: region, BucketLookup: lookup})
	if err != nil {
		return nil, err
	}
	return minioClient{c}, nil
}

func (m minioClient) ListBuckets(ctx context.Context) ([]Bucket, error) {
	bs, err := m.c.ListBuckets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Bucket, 0, len(bs))
	for _, b := range bs {
		out = append(out, Bucket{Name: b.Name, Created: b.CreationDate})
	}
	return out, nil
}

func (m minioClient) MakeBucket(ctx context.Context, name string) error {
	return m.c.MakeBucket(ctx, name, minio.MakeBucketOptions{})
}

func (m minioClient) RemoveBucket(ctx context.Context, name string) error {
	return m.c.RemoveBucket(ctx, name)
}

func (m minioClient) Objects(ctx context.Context, bucket, prefix string, limit int) ([]Object, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var out []Object
	for o := range m.c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		if len(out) >= limit {
			return nil, fmt.Errorf("more than %d objects; narrow the rule with a prefix", limit)
		}
		out = append(out, Object{Key: o.Key, Modified: o.LastModified})
	}
	return out, nil
}

func (m minioClient) RemoveObjects(ctx context.Context, bucket string, keys []string) error {
	ch := make(chan minio.ObjectInfo)
	go func() {
		defer close(ch)
		for _, k := range keys {
			select {
			case ch <- minio.ObjectInfo{Key: k}:
			case <-ctx.Done():
				return
			}
		}
	}()
	for e := range m.c.RemoveObjects(ctx, bucket, ch, minio.RemoveObjectsOptions{}) {
		if e.Err != nil {
			return e.Err
		}
	}
	return ctx.Err()
}

// client returns a bucket client for a connected S3 PaaS.
func (s *Service) client(ctx context.Context, contextName, name string) (*store.Paas, BucketClient, error) {
	p, err := s.Store.GetPaas(ctx, contextName, TypeS3, name)
	if err != nil {
		return nil, nil, err
	}
	b, err := s.open(p)
	if err != nil && len(p.Secret) > 0 {
		return p, nil, invalid("%v", err)
	}
	if p.Config["mode"] == Install {
		b.Secret = b.S3Secret
	}
	var missing []string
	for _, f := range []struct{ name, v string }{{"endpoint", p.Config["endpoint"]}, {"access key", p.Config["access_key"]}, {"secret key", b.Secret}} {
		if f.v == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return p, nil, invalid("this service has no %s yet: set it under Edit service (ShiriMiri does not create keys on a Garage it installed)", strings.Join(missing, ", "))
	}
	if s.Dial == nil {
		return p, nil, errors.New("no S3 client configured")
	}
	c, err := s.Dial(p.Config["endpoint"], p.Config["region"], p.Config["access_key"], b.Secret, p.Config["addressing"] != "virtual")
	return p, c, err
}

func bucketTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 30*time.Second)
}

func (s *Service) ListBuckets(ctx context.Context, contextName, name string) ([]Bucket, error) {
	_, c, err := s.client(ctx, contextName, name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := bucketTimeout(ctx)
	defer cancel()
	bs, err := c.ListBuckets(ctx)
	sort.Slice(bs, func(i, j int) bool { return bs[i].Name < bs[j].Name })
	return bs, err
}

func (s *Service) CreateBucket(ctx context.Context, contextName, name, bucket string) error {
	bucket = strings.TrimSpace(bucket)
	if !bucketRe.MatchString(bucket) || strings.Contains(bucket, "..") {
		return invalid("a bucket name has 3 to 63 lowercase letters, digits, dots or dashes, and starts and ends with a letter or digit")
	}
	_, c, err := s.client(ctx, contextName, name)
	if err != nil {
		return err
	}
	ctx, cancel := bucketTimeout(ctx)
	defer cancel()
	return c.MakeBucket(ctx, bucket)
}

// DeleteBucket removes an empty bucket. A bucket that still holds objects is
// refused, whatever the service would do.
func (s *Service) DeleteBucket(ctx context.Context, contextName, name, bucket string) error {
	p, c, err := s.client(ctx, contextName, name)
	if err != nil {
		return err
	}
	ctx, cancel := bucketTimeout(ctx)
	defer cancel()
	objs, err := c.Objects(ctx, bucket, "", 1)
	if err != nil && len(objs) == 0 && !strings.Contains(err.Error(), "more than") {
		return err
	}
	if len(objs) > 0 || err != nil {
		return invalid("bucket %s is not empty; delete its objects first", bucket)
	}
	if err := c.RemoveBucket(ctx, bucket); err != nil {
		return err
	}
	// its cleaning rules go with it
	rules := rulesOf(p)
	keep := rules[:0]
	for _, r := range rules {
		if r.Bucket != bucket {
			keep = append(keep, r)
		}
	}
	return s.saveRules(ctx, p, keep)
}

// CleanRule deletes the folders of a bucket whose name matches Pattern and
// whose newest object is older than OlderThanDays.
type CleanRule struct {
	ID            string `json:"id"`
	Bucket        string `json:"bucket"`
	Prefix        string `json:"prefix,omitempty"`  // where the folders live; empty: the bucket root
	Pattern       string `json:"pattern"`           // regular expression the whole folder name must match
	OlderThanDays int    `json:"days,omitempty"`    // rules saved before minutes existed
	OlderThanMin  int    `json:"minutes,omitempty"` // the age, in minutes; wins over days
}

// Age is how old a folder's newest object must be before the folder goes.
func (r CleanRule) Age() time.Duration {
	if r.OlderThanMin > 0 {
		return time.Duration(r.OlderThanMin) * time.Minute
	}
	return time.Duration(r.OlderThanDays) * 24 * time.Hour
}

// AgeText writes the age in the largest unit that divides it.
func (r CleanRule) AgeText() string {
	m := int(r.Age() / time.Minute)
	switch {
	case m%1440 == 0:
		return plural(m/1440, "day")
	case m%60 == 0:
		return plural(m/60, "hour")
	}
	return plural(m, "minute")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

func rulesOf(p *store.Paas) []CleanRule {
	var r []CleanRule
	_ = json.Unmarshal([]byte(p.Config[cleanRulesKey]), &r)
	return r
}

func (s *Service) saveRules(ctx context.Context, p *store.Paas, rules []CleanRule) error {
	if len(rules) == 0 {
		delete(p.Config, cleanRulesKey)
	} else {
		raw, _ := json.Marshal(rules)
		p.Config[cleanRulesKey] = string(raw)
	}
	return s.Store.UpdatePaas(ctx, *p)
}

func (s *Service) Rules(ctx context.Context, contextName, name, bucket string) ([]CleanRule, error) {
	p, err := s.Store.GetPaas(ctx, contextName, TypeS3, name)
	if err != nil {
		return nil, err
	}
	var out []CleanRule
	for _, r := range rulesOf(p) {
		if r.Bucket == bucket {
			out = append(out, r)
		}
	}
	return out, nil
}

func normPrefix(p string) string {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" {
		return ""
	}
	return p + "/"
}

func (s *Service) AddRule(ctx context.Context, contextName, name string, r CleanRule) error {
	r.Prefix, r.Pattern = normPrefix(r.Prefix), strings.TrimSpace(r.Pattern)
	if !bucketRe.MatchString(r.Bucket) {
		return invalid("unknown bucket")
	}
	if r.Pattern == "" {
		return invalid("give a regular expression for the folder names")
	}
	if len(r.Pattern) > 200 {
		return invalid("the regular expression is too long")
	}
	if _, err := regexp.Compile(r.Pattern); err != nil {
		return invalid("the regular expression is not valid: %v", err)
	}
	if strings.ContainsAny(r.Prefix, `*+?()[]{}|^$\\`) {
		return invalid("\"Folders live in\" is a plain path such as previews, not a regular expression; put the regular expression in \"Folder name matches\"")
	}
	if r.OlderThanMin < 1 || r.OlderThanMin > 36500*1440 {
		return invalid("the age must be at least 1 minute and at most 36500 days")
	}
	p, err := s.Store.GetPaas(ctx, contextName, TypeS3, name)
	if err != nil {
		return err
	}
	rules := rulesOf(p)
	if len(rules) >= maxRules {
		return invalid("at most %d cleaning rules per S3 service", maxRules)
	}
	id := make([]byte, 4)
	_, _ = rand.Read(id)
	r.ID = hex.EncodeToString(id)
	return s.saveRules(ctx, p, append(rules, r))
}

func (s *Service) DeleteRule(ctx context.Context, contextName, name, id string) error {
	p, err := s.Store.GetPaas(ctx, contextName, TypeS3, name)
	if err != nil {
		return err
	}
	rules := rulesOf(p)
	keep := rules[:0]
	for _, r := range rules {
		if r.ID != id {
			keep = append(keep, r)
		}
	}
	if len(keep) == len(rules) {
		return store.ErrNotFound
	}
	return s.saveRules(ctx, p, keep)
}

// Folder is one folder whose name a rule matches. Delete says whether it is
// old enough to go; the others are kept for now.
type Folder struct {
	Name    string
	Objects int
	Newest  time.Time
	Delete  bool
}

// Plan lists the folders a rule would delete now. It deletes nothing.
func plan(objs []Object, r CleanRule, now time.Time) ([]Folder, map[string][]string, error) {
	re, err := regexp.Compile(`^(?:` + r.Pattern + `)$`)
	if err != nil {
		return nil, nil, err
	}
	limit := now.Add(-r.Age())
	byFolder := map[string]*Folder{}
	keys := map[string][]string{}
	for _, o := range objs {
		rest := strings.TrimPrefix(o.Key, r.Prefix)
		i := strings.Index(rest, "/")
		if i <= 0 { // an object directly in the prefix is not in a folder
			continue
		}
		name := rest[:i]
		f := byFolder[name]
		if f == nil {
			f = &Folder{Name: name}
			byFolder[name] = f
		}
		f.Objects++
		if o.Modified.After(f.Newest) {
			f.Newest = o.Modified
		}
		keys[name] = append(keys[name], o.Key)
	}
	var out []Folder
	sel := map[string][]string{}
	for name, f := range byFolder {
		if !re.MatchString(name) {
			continue
		}
		f.Delete = f.Newest.Before(limit)
		out = append(out, *f)
		if f.Delete {
			sel[name] = keys[name]
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, sel, nil
}

// Clean runs one rule. With dryRun it only reports what would be deleted.
func (s *Service) Clean(ctx context.Context, contextName, name, ruleID string, dryRun bool) ([]Folder, error) {
	p, c, err := s.client(ctx, contextName, name)
	if err != nil {
		return nil, err
	}
	for _, r := range rulesOf(p) {
		if r.ID == ruleID {
			return s.runRule(ctx, c, r, dryRun)
		}
	}
	return nil, store.ErrNotFound
}

func (s *Service) runRule(ctx context.Context, c BucketClient, r CleanRule, dryRun bool) ([]Folder, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	objs, err := c.Objects(ctx, r.Bucket, r.Prefix, maxScan)
	if err != nil {
		return nil, err
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	folders, sel, err := plan(objs, r, now())
	if err != nil || dryRun {
		return folders, err
	}
	for _, f := range folders {
		if !f.Delete {
			continue
		}
		if err := c.RemoveObjects(ctx, r.Bucket, sel[f.Name]); err != nil {
			return folders, fmt.Errorf("delete %s%s/: %w", r.Prefix, f.Name, err)
		}
	}
	return folders, nil
}

// RunCleaner applies every cleaning rule of every connected S3 service at each
// interval, until ctx ends.
func (s *Service) RunCleaner(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.cleanAll(ctx)
		}
	}
}

func (s *Service) cleanAll(ctx context.Context) {
	cs, err := s.Store.ListContexts(ctx)
	if err != nil {
		s.logf("clean: %v", err)
		return
	}
	for _, c := range cs {
		all, err := s.Store.ListPaas(ctx, c.Name)
		if err != nil {
			s.logf("clean %s: %v", c.Name, err)
			continue
		}
		for _, p := range all {
			if p.Type != TypeS3 || len(rulesOf(&p)) == 0 || (p.Status != StatusConnected && p.Status != StatusInstalled) {
				continue
			}
			_, cl, err := s.client(ctx, p.Context, p.Name)
			if err != nil {
				s.logf("clean %s/%s: %v", p.Context, p.Name, err)
				continue
			}
			for _, r := range rulesOf(&p) {
				fs, err := s.runRule(ctx, cl, r, false)
				if err != nil {
					s.logf("clean %s/%s %s: %v", p.Context, p.Name, r.Bucket, err)
				} else if len(fs) > 0 {
					s.logf("clean %s/%s %s: deleted %d folder(s)", p.Context, p.Name, r.Bucket, len(fs))
				}
			}
		}
	}
}
