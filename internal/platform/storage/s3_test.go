package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
)

func TestNoopStoreDisabled(t *testing.T) {
	t.Parallel()

	store, err := New(config.StorageConfig{Provider: "local"})
	if err != nil {
		t.Fatalf("New(local) error = %v", err)
	}
	if store.Enabled() {
		t.Fatalf("expected noop store to be disabled")
	}
	if err := store.PutObject(context.Background(), "a/b.pdf", "application/pdf", []byte("pdf")); !errors.Is(err, ErrStorageUnavailable) {
		t.Fatalf("PutObject err = %v, want ErrStorageUnavailable", err)
	}
	if _, err := store.GetObject(context.Background(), "a/b.pdf"); !errors.Is(err, ErrStorageUnavailable) {
		t.Fatalf("GetObject err = %v, want ErrStorageUnavailable", err)
	}
	if _, _, err := store.PresignGetURL("a/b.pdf", time.Minute, "inv.pdf"); !errors.Is(err, ErrStorageUnavailable) {
		t.Fatalf("PresignGetURL err = %v, want ErrStorageUnavailable", err)
	}
}

func TestS3StorePutGetAndPresign(t *testing.T) {
	t.Parallel()

	objects := make(map[string][]byte)
	var lastPutAuth, lastPutSHA, lastPutType string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			lastPutAuth = r.Header.Get("Authorization")
			lastPutSHA = r.Header.Get("x-amz-content-sha256")
			lastPutType = r.Header.Get("Content-Type")
			body, _ := io.ReadAll(r.Body)
			objects[r.URL.Path] = body
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if data, ok := objects[r.URL.Path]; ok {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	store, err := NewS3Store(config.StorageConfig{
		Provider:    "s3",
		Endpoint:    srv.URL,
		Region:      "eu-central-003",
		Bucket:      "aibos-test-bucket",
		AccessKey:   "b2_key_id",
		SecretKey:   "b2_secret_key",
		HTTPTimeout: 5 * time.Second,
		PresignTTL:  15 * time.Minute,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewS3Store error = %v", err)
	}
	store.nowFn = func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) }

	key := "businesses/biz-1/invoices/inv-1/v1.pdf"
	pdf := []byte("%PDF-1.4\nhello")
	if err := store.PutObject(context.Background(), key, "application/pdf", pdf); err != nil {
		t.Fatalf("PutObject error = %v", err)
	}

	if !strings.Contains(lastPutAuth, "AWS4-HMAC-SHA256 Credential=b2_key_id/20261215/eu-central-003/s3/aws4_request") {
		t.Fatalf("unexpected Authorization header: %s", lastPutAuth)
	}
	if lastPutSHA != sha256Hex(pdf) {
		t.Fatalf("x-amz-content-sha256 = %q, want %q", lastPutSHA, sha256Hex(pdf))
	}
	if lastPutType != "application/pdf" {
		t.Fatalf("Content-Type = %q, want application/pdf", lastPutType)
	}

	got, err := store.GetObject(context.Background(), key)
	if err != nil {
		t.Fatalf("GetObject error = %v", err)
	}
	if !bytes.Equal(got, pdf) {
		t.Fatalf("GetObject = %q, want %q", got, pdf)
	}

	if _, err := store.GetObject(context.Background(), "businesses/biz-1/invoices/missing.pdf"); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("missing GetObject err = %v, want ErrObjectNotFound", err)
	}

	signedURL, exp, err := store.PresignGetURL(key, 30*time.Minute, "INV-1001.pdf")
	if err != nil {
		t.Fatalf("PresignGetURL error = %v", err)
	}
	if !exp.Equal(time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)) {
		t.Fatalf("unexpected presign expiry: %v", exp)
	}

	parsed, err := url.Parse(signedURL)
	if err != nil {
		t.Fatalf("parse signed URL: %v", err)
	}
	if parsed.Path != "/aibos-test-bucket/"+key {
		t.Fatalf("signed path = %q, want /aibos-test-bucket/%s", parsed.Path, key)
	}
	q := parsed.Query()
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || q.Get("X-Amz-Expires") != "1800" || q.Get("X-Amz-SignedHeaders") != "host" || q.Get("X-Amz-Signature") == "" {
		t.Fatalf("unexpected signed query params: %v", q)
	}
	if gotDisp := q.Get("response-content-disposition"); gotDisp != `attachment; filename="INV-1001.pdf"` {
		t.Fatalf("response-content-disposition = %q", gotDisp)
	}
}

func TestS3StoreRejectsInvalidKeys(t *testing.T) {
	t.Parallel()

	store, err := NewS3Store(config.StorageConfig{
		Provider:  "s3",
		Endpoint:  "https://s3.eu-central-003.backblazeb2.com",
		Region:    "eu-central-003",
		Bucket:    "bucket",
		AccessKey: "key",
		SecretKey: "secret",
	}, nil)
	if err != nil {
		t.Fatalf("NewS3Store error = %v", err)
	}

	for _, bad := range []string{"", "/leading", "trailing/", "a//b", "../secret", "a/../b", `a\b`} {
		if err := store.PutObject(context.Background(), bad, "application/pdf", []byte("x")); !errors.Is(err, ErrInvalidObjectKey) {
			t.Errorf("PutObject(%q) = %v, want ErrInvalidObjectKey", bad, err)
		}
	}
}
