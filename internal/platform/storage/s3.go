package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
)

const (
	emptySHA256          = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxGetObjectBytes    = 32 << 20
	maxErrorResponseSize = 8 << 10
	defaultPresignTTL    = 15 * time.Minute
	maxPresignTTL        = 7 * 24 * time.Hour
)

var (
	ErrStorageUnavailable = errors.New("object storage is unavailable or unconfigured")
	ErrObjectNotFound     = errors.New("object not found in storage")
	ErrInvalidObjectKey   = errors.New("invalid object storage key")
)

// ObjectStore provides private tenant-scoped object storage operations.
type ObjectStore interface {
	Enabled() bool
	PutObject(ctx context.Context, key, contentType string, data []byte) error
	GetObject(ctx context.Context, key string) ([]byte, error)
	PresignGetURL(key string, ttl time.Duration, downloadFilename string) (string, time.Time, error)
}

// New constructs an ObjectStore from configuration, returning a disabled NoopStore when S3 is unconfigured.
func New(cfg config.StorageConfig, httpClient ...*http.Client) (ObjectStore, error) {
	if !cfg.Enabled() {
		return NoopStore{}, nil
	}
	var client *http.Client
	if len(httpClient) > 0 {
		client = httpClient[0]
	}
	return NewS3Store(cfg, client)
}

// NoopStore is used locally when external object storage is disabled.
type NoopStore struct{}

func (NoopStore) Enabled() bool { return false }

func (NoopStore) PutObject(context.Context, string, string, []byte) error {
	return ErrStorageUnavailable
}

func (NoopStore) GetObject(context.Context, string) ([]byte, error) {
	return nil, ErrStorageUnavailable
}

func (NoopStore) PresignGetURL(string, time.Duration, string) (string, time.Time, error) {
	return "", time.Time{}, ErrStorageUnavailable
}

// S3Store implements an AWS Signature V4 path-style S3 client compatible with Backblaze B2, Cloudflare R2, MinIO, and AWS S3.
type S3Store struct {
	endpoint   *url.URL
	region     string
	bucket     string
	accessKey  string
	secretKey  string
	presignTTL time.Duration
	client     *http.Client
	nowFn      func() time.Time
}

func NewS3Store(cfg config.StorageConfig, client *http.Client) (*S3Store, error) {
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid storage endpoint URL")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "auto"
	}
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		return nil, fmt.Errorf("storage bucket must not be empty")
	}
	timeout := cfg.HTTPTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	presignTTL := cfg.PresignTTL
	if presignTTL <= 0 {
		presignTTL = defaultPresignTTL
	}
	return &S3Store{
		endpoint:   parsed,
		region:     region,
		bucket:     bucket,
		accessKey:  strings.TrimSpace(cfg.AccessKey),
		secretKey:  strings.TrimSpace(cfg.SecretKey),
		presignTTL: presignTTL,
		client:     client,
		nowFn:      func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *S3Store) Enabled() bool {
	return s != nil && s.accessKey != "" && s.secretKey != "" && s.bucket != "" && s.endpoint != nil
}

func (s *S3Store) PutObject(ctx context.Context, key, contentType string, data []byte) error {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return err
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}

	payloadHash := sha256Hex(data)
	canonicalURI := s.canonicalURI(cleanKey)
	targetURL := s.buildURL(canonicalURI, "")

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("build PutObject request: %w", err)
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", contentType)
	s.signRequestHeaders(req, http.MethodPut, canonicalURI, "", payloadHash, s.nowFn())

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: PutObject failed: %v", ErrStorageUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseSize))
	return fmt.Errorf("%w: PutObject HTTP %d: %s", ErrStorageUnavailable, resp.StatusCode, strings.TrimSpace(string(errSnippet)))
}

func (s *S3Store) GetObject(ctx context.Context, key string) ([]byte, error) {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return nil, err
	}

	canonicalURI := s.canonicalURI(cleanKey)
	targetURL := s.buildURL(canonicalURI, "")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build GetObject request: %w", err)
	}
	s.signRequestHeaders(req, http.MethodGet, canonicalURI, "", emptySHA256, s.nowFn())

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: GetObject failed: %v", ErrStorageUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponseSize))
		return nil, fmt.Errorf("%w: GetObject HTTP %d: %s", ErrStorageUnavailable, resp.StatusCode, strings.TrimSpace(string(errSnippet)))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGetObjectBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read GetObject body: %w", err)
	}
	if len(body) > maxGetObjectBytes {
		return nil, fmt.Errorf("object exceeds maximum supported size")
	}
	return body, nil
}

func (s *S3Store) PresignGetURL(key string, ttl time.Duration, downloadFilename string) (string, time.Time, error) {
	cleanKey, err := validateObjectKey(key)
	if err != nil {
		return "", time.Time{}, err
	}
	if ttl <= 0 {
		ttl = s.presignTTL
	}
	if ttl > maxPresignTTL {
		ttl = maxPresignTTL
	}
	ttlSecs := int64(ttl.Seconds())
	if ttlSecs <= 0 {
		ttlSecs = int64(defaultPresignTTL.Seconds())
	}

	now := s.nowFn().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := amzDate[:8]
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)

	params := map[string]string{
		"X-Amz-Algorithm":     "AWS4-HMAC-SHA256",
		"X-Amz-Credential":    s.accessKey + "/" + scope,
		"X-Amz-Date":          amzDate,
		"X-Amz-Expires":       strconv.FormatInt(ttlSecs, 10),
		"X-Amz-SignedHeaders": "host",
	}
	if safeName := sanitizeFilename(downloadFilename); safeName != "" {
		params["response-content-disposition"] = fmt.Sprintf(`attachment; filename="%s"`, safeName)
	}

	canonicalQuery := buildCanonicalQuery(params)
	canonicalURI := s.canonicalURI(cleanKey)
	hostHeader := strings.ToLower(s.endpoint.Host)
	canonicalHeaders := "host:" + hostHeader + "\n"
	canonicalRequest := strings.Join([]string{
		http.MethodGet,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signature := hex.EncodeToString(hmacSHA256(s.signingKey(dateStamp), stringToSign))
	fullQuery := canonicalQuery + "&X-Amz-Signature=" + signature
	return s.buildURL(canonicalURI, fullQuery), now.Add(time.Duration(ttlSecs) * time.Second), nil
}

func (s *S3Store) signRequestHeaders(req *http.Request, method, canonicalURI, canonicalQuery, payloadHash string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := amzDate[:8]
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)

	req.Host = s.endpoint.Host
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	hostHeader := strings.ToLower(s.endpoint.Host)
	canonicalHeaders := strings.Join([]string{
		"host:" + hostHeader,
		"x-amz-content-sha256:" + payloadHash,
		"x-amz-date:" + amzDate,
	}, "\n") + "\n"
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"

	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	signature := hex.EncodeToString(hmacSHA256(s.signingKey(dateStamp), stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.accessKey,
		scope,
		signedHeaders,
		signature,
	))
}

func (s *S3Store) signingKey(dateStamp string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+s.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, s.region)
	kService := hmacSHA256(kRegion, "s3")
	return hmacSHA256(kService, "aws4_request")
}

func (s *S3Store) canonicalURI(cleanKey string) string {
	basePath := strings.TrimRight(s.endpoint.Path, "/")
	escapedBucket := encodeS3Segment(s.bucket)
	escapedKey := encodeS3Path(cleanKey)
	if basePath == "" {
		return "/" + escapedBucket + "/" + escapedKey
	}
	return encodeS3Path(strings.TrimLeft(basePath, "/")) + "/" + escapedBucket + "/" + escapedKey
}

func (s *S3Store) buildURL(canonicalURI, rawQuery string) string {
	u := url.URL{
		Scheme:   s.endpoint.Scheme,
		Host:     s.endpoint.Host,
		Path:     canonicalURI,
		RawPath:  canonicalURI,
		RawQuery: rawQuery,
	}
	return u.String()
}

func validateObjectKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.HasSuffix(trimmed, "/") || strings.Contains(trimmed, "\\") {
		return "", ErrInvalidObjectKey
	}
	parts := strings.Split(trimmed, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", ErrInvalidObjectKey
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || strings.HasPrefix(cleaned, "..") {
		return "", ErrInvalidObjectKey
	}
	return cleaned, nil
}

func buildCanonicalQuery(params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, encodeS3Segment(k)+"="+encodeS3Segment(params[k]))
	}
	return strings.Join(pairs, "&")
}

func encodeS3Path(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = encodeS3Segment(part)
	}
	return strings.Join(parts, "/")
}

func encodeS3Segment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func sanitizeFilename(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}
