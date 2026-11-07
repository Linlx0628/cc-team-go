package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"cc-team-go/internal/config"
)

func runStoreContract(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	key := "reports/2026/run-1.html"
	body := []byte("<html>report</html>")
	if n, err := s.Put(ctx, key, bytes.NewReader(body), "text/html"); err != nil || n != int64(len(body)) {
		t.Fatalf("put = %d, %v", n, err)
	}
	rc, info, err := s.Get(ctx, key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, body) || info.Size != int64(len(body)) || info.ContentType != "text/html" {
		t.Fatalf("get mismatch: %q %+v", got, info)
	}
	if info.Checksum != "" && info.Checksum != HashBytes(body) {
		t.Fatalf("checksum = %q", info.Checksum)
	}
	if _, err := s.Stat(ctx, key); err != nil {
		t.Fatalf("stat: %v", err)
	}
	list, err := s.List(ctx, "reports/", 10)
	if err != nil || len(list) != 1 || list[0].Key != key {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, _, err := s.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get deleted = %v", err)
	}
	if _, err := s.Stat(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stat deleted = %v", err)
	}
}

func TestFSContract(t *testing.T) {
	s, err := NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runStoreContract(t, s)
}

func TestMemoryContract(t *testing.T) {
	runStoreContract(t, NewMemory())
}

func TestKeySafety(t *testing.T) {
	if _, err := cleanKey("../etc/passwd"); err == nil {
		t.Fatal("traversal key accepted")
	}
	if _, err := cleanKey("a//b"); err == nil {
		t.Fatal("double slash accepted")
	}
	if _, err := cleanKey("/abs"); err != nil {
		t.Fatalf("leading slash should be trimmed: %v", err)
	}
}

func TestContentKey(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	key := ContentKey(sum, ".html")
	if !strings.HasPrefix(key, "sha256/ab/ab/") || !strings.HasSuffix(key, ".html") {
		t.Fatalf("key = %s", key)
	}
}

func TestNewStore(t *testing.T) {
	cfg := config.Default()
	cfg.Blob.Driver = "memory"
	if s, err := New(cfg); err != nil || s == nil {
		t.Fatalf("memory: %v", err)
	}
	cfg.Blob.Driver = "fs"
	cfg.Blob.FSDir = t.TempDir()
	if s, err := New(cfg); err != nil || s == nil {
		t.Fatalf("fs: %v", err)
	}
	cfg.Blob.Driver = "s3"
	if _, err := New(cfg); err == nil {
		t.Fatal("s3 without endpoint should fail")
	}
	cfg.Blob.Driver = "bogus"
	if _, err := New(cfg); err == nil {
		t.Fatal("unknown driver should fail")
	}
}
