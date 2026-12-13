package imagestore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// S3Config describes a path-style S3 endpoint (s3lite in production).
type S3Config struct {
	Endpoint  string
	Region    string
	Bucket    string
	Prefix    string
	AccessKey string
	SecretKey string
}

type s3Backend struct {
	endpoint  string
	basePath  string
	host      string
	region    string
	bucket    string
	prefix    string
	accessKey string
	secretKey string
	client    *http.Client
	now       func() time.Time
}

// NewS3 stores original image bytes in a private S3 prefix.
func NewS3(cfg S3Config) (*Store, error) {
	backend, err := newS3Backend(cfg)
	if err != nil {
		return nil, err
	}
	return newStore(backend), nil
}

func newS3Backend(cfg S3Config) (*s3Backend, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	bucket := strings.TrimSpace(cfg.Bucket)
	access := strings.TrimSpace(cfg.AccessKey)
	secret := strings.TrimSpace(cfg.SecretKey)
	base, err := url.Parse(endpoint)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" ||
		bucket == "" || strings.Contains(bucket, "/") || access == "" || secret == "" {
		return nil, fmt.Errorf("invalid private image S3 configuration")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if prefix != "" {
		prefix += "/"
	}
	return &s3Backend{
		endpoint:  base.Scheme + "://" + base.Host,
		basePath:  s3PathEscape(strings.TrimRight(base.Path, "/")),
		host:      base.Host,
		region:    region,
		bucket:    s3PathEscape(bucket),
		prefix:    prefix,
		accessKey: access,
		secretKey: secret,
		client: &http.Client{
			Timeout:       60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *s3Backend) objectPath(id string) string {
	return s.basePath + "/" + s.bucket + "/" + s3PathEscape(s.prefix+id)
}

func (s *s3Backend) logFailure(ctx context.Context, method string, res *http.Response, err error) {
	if err != nil {
		slog.WarnContext(ctx, "s3 image store request failed", "method", method, "error", err)
		return
	}
	snippet, _ := io.ReadAll(io.LimitReader(res.Body, 256))
	slog.WarnContext(ctx, "s3 image store unexpected status",
		"method", method, "status", res.StatusCode, "body", strings.TrimSpace(string(snippet)))
}

func (s *s3Backend) put(ctx context.Context, id string, data []byte) error {
	res, err := s.do(ctx, http.MethodPut, s.objectPath(id), data)
	if err != nil {
		s.logFailure(ctx, http.MethodPut, nil, err)
		return ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent && res.StatusCode != http.StatusCreated {
		s.logFailure(ctx, http.MethodPut, res, nil)
		return ErrUnavailable
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	return nil
}

func (s *s3Backend) get(ctx context.Context, id string) ([]byte, error) {
	res, err := s.do(ctx, http.MethodGet, s.objectPath(id), nil)
	if err != nil {
		s.logFailure(ctx, http.MethodGet, nil, err)
		return nil, ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		s.logFailure(ctx, http.MethodGet, res, nil)
		return nil, ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, MaxImageBytes+1))
	if err != nil || len(data) > MaxImageBytes {
		slog.WarnContext(ctx, "s3 image store read failed", "error", err, "size_exceeded", len(data) > MaxImageBytes)
		return nil, ErrUnavailable
	}
	return data, nil
}

func (s *s3Backend) delete(ctx context.Context, id string) error {
	res, err := s.do(ctx, http.MethodDelete, s.objectPath(id), nil)
	if err != nil {
		s.logFailure(ctx, http.MethodDelete, nil, err)
		return ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent && res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNotFound {
		s.logFailure(ctx, http.MethodDelete, res, nil)
		return ErrUnavailable
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	return nil
}

func (s *s3Backend) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	if body == nil {
		body = []byte{}
	}
	stamp := s.now().Format("20060102T150405Z")
	payload := sha256Hex(body)
	canonical := strings.Join([]string{
		method,
		path,
		"",
		"host:" + s.host,
		"x-amz-content-sha256:" + payload,
		"x-amz-date:" + stamp,
		"",
		"host;x-amz-content-sha256;x-amz-date",
		payload,
	}, "\n")
	scope := stamp[:8] + "/" + s.region + "/s3/aws4_request"
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope, sha256Hex([]byte(canonical))}, "\n")
	signing := []byte("AWS4" + s.secretKey)
	for _, part := range []string{stamp[:8], s.region, "s3", "aws4_request"} {
		signing = hmacSHA256(signing, []byte(part))
	}
	signature := hex.EncodeToString(hmacSHA256(signing, []byte(toSign)))
	req, err := http.NewRequestWithContext(ctx, method, s.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Host", s.host)
	req.Header.Set("x-amz-date", stamp)
	req.Header.Set("x-amz-content-sha256", payload)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.accessKey+"/"+scope+", SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature="+signature)
	if method == http.MethodPut || method == http.MethodPost {
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = int64(len(body))
	}
	return s.client.Do(req)
}

func s3PathEscape(key string) string {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || c == '/' {
			b.WriteByte(c)
			continue
		}
		b.WriteString(fmt.Sprintf("%%%02X", c))
	}
	return b.String()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}
