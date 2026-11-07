package config

import "testing"

func TestApplyEnvBlobAndAdmin(t *testing.T) {
	t.Setenv("CC_BLOB_DRIVER", "s3")
	t.Setenv("CC_BLOB_S3_ENDPOINT", "http://minio:9000")
	t.Setenv("CC_BLOB_S3_BUCKET", "cc-team")
	t.Setenv("CC_BLOB_S3_ACCESS_KEY", "ak")
	t.Setenv("CC_BLOB_S3_SECRET_KEY", "sk")
	t.Setenv("CC_BLOB_S3_REGION", "us-east-1")
	t.Setenv("CC_BLOB_S3_FORCE_PATH_STYLE", "true")
	t.Setenv("CC_ADMIN_USERNAME", "boss")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Blob.Driver != "s3" || cfg.Blob.S3.Endpoint != "http://minio:9000" ||
		cfg.Blob.S3.Bucket != "cc-team" || cfg.Blob.S3.AccessKeyID != "ak" ||
		cfg.Blob.S3.SecretAccessKey != "sk" || cfg.Blob.S3.Region != "us-east-1" || !cfg.Blob.S3.ForcePathStyle {
		t.Fatalf("blob env not applied: %+v", cfg.Blob)
	}
	if cfg.Admin.Username != "boss" {
		t.Fatalf("admin username = %q", cfg.Admin.Username)
	}
}
