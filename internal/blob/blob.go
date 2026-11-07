// Package blob provides the artifact storage abstraction used by code review
// reports, exports and other generated files.
//
// The default driver is a local filesystem directory (fastest: no network hop,
// sequential writes). Multi-instance deployments switch to any S3-compatible
// endpoint (AWS S3, MinIO, Alibaba OSS, Tencent COS, Huawei OBS).
package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// ErrNotFound is returned when a key does not exist.
var ErrNotFound = errors.New("blob not found")

// Store is the object storage contract.
type Store interface {
	// Put stores an object and returns its size.
	Put(ctx context.Context, key string, r io.Reader, contentType string) (int64, error)
	// Get returns an object reader and its metadata.
	Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
	// Stat returns metadata without opening the body.
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	// Delete removes an object (missing keys are not an error).
	Delete(ctx context.Context, key string) error
	// List returns objects with the given prefix, up to limit entries.
	List(ctx context.Context, prefix string, limit int) ([]ObjectInfo, error)
	// Ping verifies the backend is reachable.
	Ping(ctx context.Context) error
	// Close releases resources.
	Close() error
}

// ObjectInfo describes a stored object.
type ObjectInfo struct {
	Key         string
	Size        int64
	ContentType string
	Checksum    string // sha256 hex when known
	ModTime     time.Time
}

// ContentKey builds the canonical content-addressed key:
// sha256/<first2>/<next2>/<hash>. Extension is optional and appended verbatim.
func ContentKey(sum, ext string) string {
	sum = strings.ToLower(strings.TrimSpace(sum))
	if len(sum) < 4 {
		return "sha256/" + sum + ext
	}
	return "sha256/" + sum[:2] + "/" + sum[2:4] + "/" + sum + ext
}

// HashBytes returns the sha256 hex of b.
func HashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// cleanKey rejects traversal and absolute keys.
func cleanKey(key string) (string, error) {
	key = strings.TrimSpace(strings.ReplaceAll(key, "\\", "/"))
	key = strings.TrimPrefix(key, "/")
	if key == "" || strings.Contains(key, "..") || strings.Contains(key, "//") {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	return key, nil
}

// New builds the configured store.
func New(cfg *config.Config) (Store, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Blob.Driver)) {
	case "", "fs", "file", "filesystem":
		dir := cfg.Blob.FSDir
		if dir == "" {
			dir = "./data/blobs"
		}
		return NewFS(dir)
	case "memory":
		return NewMemory(), nil
	case "s3", "minio", "oss":
		return NewS3(S3Options{
			Endpoint:        cfg.Blob.S3.Endpoint,
			Region:          cfg.Blob.S3.Region,
			Bucket:          cfg.Blob.S3.Bucket,
			AccessKeyID:     cfg.Blob.S3.AccessKeyID,
			SecretAccessKey: cfg.Blob.S3.SecretAccessKey,
			ForcePathStyle:  cfg.Blob.S3.ForcePathStyle,
		})
	default:
		return nil, fmt.Errorf("unsupported blob driver %q", cfg.Blob.Driver)
	}
}

// S3Options configures any S3-compatible endpoint.
type S3Options struct {
	Endpoint        string
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	ForcePathStyle  bool
}
