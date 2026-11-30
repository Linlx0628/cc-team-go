package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"cc-team-go/internal/config"
)

// TestS3Live 是可选的 S3/MinIO 端到端测试：
//
//	CC_TEST_S3_ENDPOINT=http://127.0.0.1:9090 CC_TEST_S3_BUCKET=cc-team \
//	CC_TEST_S3_ACCESS_KEY=foo CC_TEST_S3_SECRET_KEY=bar \
//	go test ./internal/blob -run TestS3Live -count=1
func TestS3Live(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("CC_TEST_S3_ENDPOINT"))
	if endpoint == "" {
		t.Skip("CC_TEST_S3_ENDPOINT not set")
	}
	bucket := envOr("CC_TEST_S3_BUCKET", "cc-team")
	accessKey := envOr("CC_TEST_S3_ACCESS_KEY", "foo")
	secretKey := envOr("CC_TEST_S3_SECRET_KEY", "bar")
	region := envOr("CC_TEST_S3_REGION", "us-east-1")

	cfg := config.Default()
	cfg.Blob.Driver = "s3"
	cfg.Blob.S3.Endpoint = endpoint
	cfg.Blob.S3.Bucket = bucket
	cfg.Blob.S3.Region = region
	cfg.Blob.S3.AccessKeyID = accessKey
	cfg.Blob.S3.SecretAccessKey = secretKey
	cfg.Blob.S3.ForcePathStyle = true

	ctx := context.Background()
	client, err := minio.New(strings.TrimPrefix(strings.TrimPrefix(endpoint, "http://"), "https://"), &minio.Options{
		Creds:        credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure:       strings.HasPrefix(endpoint, "https://"),
		Region:       region,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		t.Fatalf("minio client: %v", err)
	}
	exists, err := client.BucketExists(ctx, bucket)
	if err != nil {
		t.Fatalf("bucket exists: %v", err)
	}
	if !exists {
		if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: region}); err != nil {
			t.Fatalf("make bucket: %v", err)
		}
	}

	st, err := New(cfg)
	if err != nil {
		t.Fatalf("blob.New(s3): %v", err)
	}
	defer st.Close()
	if err := st.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	payload := []byte("hello object storage")
	key := "test/live-object.txt"
	if _, err := st.Put(ctx, key, bytes.NewReader(payload), "text/plain"); err != nil {
		t.Fatalf("put: %v", err)
	}
	rc, info, err := st.Get(ctx, key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, payload) || info.Size != int64(len(payload)) {
		t.Fatalf("get body=%q size=%d", got, info.Size)
	}
	if _, err := st.Stat(ctx, key); err != nil {
		t.Fatalf("stat: %v", err)
	}
	list, err := st.List(ctx, "test/", 10)
	if err != nil || len(list) == 0 {
		t.Fatalf("list=%v err=%v", list, err)
	}
	if err := st.Delete(ctx, key); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, _, err := st.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete get err=%v", err)
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
