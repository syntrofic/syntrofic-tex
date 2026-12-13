package blobstore

import (
	"fmt"
	"os"
	"strings"
)

const (
	envS3Endpoint    = "SYNTROFIC_TEX_S3_ENDPOINT"
	envS3Region      = "SYNTROFIC_TEX_S3_REGION"
	envS3Bucket      = "SYNTROFIC_TEX_S3_BUCKET"
	envS3Prefix      = "SYNTROFIC_TEX_S3_PREFIX"
	envS3AccessKey   = "SYNTROFIC_TEX_S3_ACCESS_KEY_ID"
	envS3SecretKey   = "SYNTROFIC_TEX_S3_SECRET_ACCESS_KEY"
	envBlobStoreDir  = "SYNTROFIC_TEX_BLOB_STORE_DIR"
	envImageStoreDir = "SYNTROFIC_TEX_IMAGE_STORE_DIR"
)

// FromEnv builds the unified blob store from process environment.
// Production uses path-style S3 (s3lite) or a local directory.
func FromEnv() (*Store, error) {
	cfg, err := s3ConfigFromEnv()
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		return NewS3(*cfg)
	}
	if dir := strings.TrimSpace(os.Getenv(envBlobStoreDir)); dir != "" {
		return NewDirectory(dir)
	}
	if dir := strings.TrimSpace(os.Getenv(envImageStoreDir)); dir != "" {
		return NewDirectory(dir)
	}
	return nil, nil
}

func s3ConfigFromEnv() (*S3Config, error) {
	endpoint := strings.TrimSpace(os.Getenv(envS3Endpoint))
	region := strings.TrimSpace(os.Getenv(envS3Region))
	bucket := strings.TrimSpace(os.Getenv(envS3Bucket))
	prefix := strings.TrimSpace(os.Getenv(envS3Prefix))
	access, err := credentialFromEnv(envS3AccessKey)
	if err != nil {
		return nil, err
	}
	secret, err := credentialFromEnv(envS3SecretKey)
	if err != nil {
		return nil, err
	}
	present := []string{}
	missing := []string{}
	add := func(name, value string) {
		if value != "" {
			present = append(present, name)
		} else {
			missing = append(missing, name)
		}
	}
	add(envS3Endpoint, endpoint)
	add(envS3Bucket, bucket)
	add(envS3AccessKey, access)
	add(envS3SecretKey, secret)
	if len(present) == 0 {
		return nil, nil
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("incomplete private image S3 configuration; missing %s", strings.Join(missing, ", "))
	}
	if prefix == "" {
		prefix = "syntrofic-tex/"
	}
	return &S3Config{
		Endpoint:  endpoint,
		Region:    region,
		Bucket:    bucket,
		Prefix:    prefix,
		AccessKey: access,
		SecretKey: secret,
	}, nil
}

func credentialFromEnv(name string) (string, error) {
	if path := strings.TrimSpace(os.Getenv(name + "_FILE")); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("cannot read %s_FILE", name)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return strings.TrimSpace(os.Getenv(name)), nil
}
