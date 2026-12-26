package paas

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// TestRealS3 runs the bucket features against a real S3 service. It is skipped
// unless SHIRIMIRI_TEST_S3_ENDPOINT, _ACCESS and _SECRET are set (optionally
// SHIRIMIRI_TEST_S3_REGION, e.g. garage).
func TestRealS3(t *testing.T) {
	ep, ak, sk := os.Getenv("SHIRIMIRI_TEST_S3_ENDPOINT"), os.Getenv("SHIRIMIRI_TEST_S3_ACCESS"), os.Getenv("SHIRIMIRI_TEST_S3_SECRET")
	if ep == "" || ak == "" || sk == "" {
		t.Skip("SHIRIMIRI_TEST_S3_* not set")
	}
	region := os.Getenv("SHIRIMIRI_TEST_S3_REGION")
	ctx := context.Background()
	s, _, _ := newS3Svc(t)
	s.Dial = DialBuckets
	if err := s.Create(ctx, Input{Context: "dev", Name: "real", Type: TypeS3, Mode: Connect, Endpoint: ep, Region: region, Access: ak, SecretKey: sk}); err != nil {
		t.Fatal(err)
	}
	u := strings.TrimPrefix(strings.TrimPrefix(ep, "http://"), "https://")
	mc, err := minio.New(u, &minio.Options{Creds: credentials.NewStaticV4(ak, sk, ""), Secure: strings.HasPrefix(ep, "https"), Region: region})
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string) {
		t.Helper()
		if _, err := mc.PutObject(ctx, "shiri-it", key, strings.NewReader("x"), 1, minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	bucket := "shiri-it"
	if err := mc.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil { // buckets are not created by ShiriMiri
		t.Fatal(err)
	}
	bs, err := s.ListBuckets(ctx, "dev", "real")
	found := false
	for _, b := range bs {
		found = found || b.Name == bucket
	}
	if err != nil || !found {
		t.Fatalf("list: %v %v", bs, err)
	}
	put("pr-1/a")
	put("pr-1/sub/b")
	put("pr-2/a")
	put("main/a")
	put("top.txt")
	if err := s.DeleteBucket(ctx, "dev", "real", bucket); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("non-empty bucket must be refused: %v", err)
	}
	t0 := time.Now()
	time.Sleep(4 * time.Second)
	put("pr-2/new") // a folder with one recent object is kept
	s.Now = func() time.Time { return t0.Add(30*24*time.Hour + 2*time.Second) }
	if err := s.AddRule(ctx, "dev", "real", CleanRule{Bucket: bucket, Pattern: "pr-[0-9]+", OlderThanMin: 30 * 1440}); err != nil {
		t.Fatal(err)
	}
	rules, _ := s.Rules(ctx, "dev", "real", bucket)
	prev, err := s.Clean(ctx, "dev", "real", rules[0].ID, true)
	if err != nil || len(prev) != 2 || prev[0].Name != "pr-1" || !prev[0].Delete || prev[0].Objects != 2 || prev[1].Delete {
		t.Fatalf("preview: %v %v", prev, err)
	}
	objs, _ := DialAndList(t, ctx, s)
	if objs != 6 {
		t.Fatalf("preview deleted something: %d objects", objs)
	}
	done, err := s.Clean(ctx, "dev", "real", rules[0].ID, false)
	if err != nil || len(done) != 2 || done[0].Name != "pr-1" {
		t.Fatalf("run: %v %v", done, err)
	}
	if n, keys := DialAndList(t, ctx, s); n != 4 {
		t.Fatalf("left %v", keys)
	}
	// empty the bucket and delete it
	for o := range mc.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
		_ = mc.RemoveObject(ctx, bucket, o.Key, minio.RemoveObjectOptions{})
	}
	if err := s.DeleteBucket(ctx, "dev", "real", bucket); err != nil {
		t.Fatal(err)
	}
	if bs, _ := s.ListBuckets(ctx, "dev", "real"); len(bs) != 0 {
		for _, b := range bs {
			if b.Name == bucket {
				t.Fatal("bucket still listed")
			}
		}
	}
}

// DialAndList counts the objects of the test bucket.
func DialAndList(t *testing.T, ctx context.Context, s *Service) (int, []string) {
	t.Helper()
	_, c, err := s.client(ctx, "dev", "real")
	if err != nil {
		t.Fatal(err)
	}
	objs, err := c.Objects(ctx, "shiri-it", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range objs {
		keys = append(keys, o.Key)
	}
	return len(objs), keys
}
