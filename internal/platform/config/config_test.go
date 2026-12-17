package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadFromUsesSafeLocalDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFrom(mapLookup(map[string]string{"APP_ENV": "local"}))
	if err != nil {
		t.Fatalf("LoadFrom() error = %v", err)
	}

	if cfg.App.Environment != EnvironmentLocal {
		t.Fatalf("Environment = %q, want local", cfg.App.Environment)
	}
	if cfg.HTTP.Addr != ":8080" {
		t.Fatalf("HTTP address = %q, want :8080", cfg.HTTP.Addr)
	}
	if cfg.Postgres.URL != "postgres://aibos:aibos_local@localhost:5432/aibos?sslmode=disable" {
		t.Fatalf("unexpected local PostgreSQL URL")
	}
	if cfg.Redis.URL != "redis://localhost:6379/0" {
		t.Fatalf("unexpected local Redis URL")
	}
	if cfg.HTTP.MaxBodyBytes != 1<<20 {
		t.Fatalf("MaxBodyBytes = %d, want %d", cfg.HTTP.MaxBodyBytes, 1<<20)
	}
}

func TestLoadFromRequiresEnvironment(t *testing.T) {
	t.Parallel()

	_, err := LoadFrom(mapLookup(nil))
	if err == nil || !strings.Contains(err.Error(), "APP_ENV is required") {
		t.Fatalf("LoadFrom() error = %v, want APP_ENV required error", err)
	}
}

func TestLoadFromRejectsMissingProductionConfiguration(t *testing.T) {
	t.Parallel()

	_, err := LoadFrom(mapLookup(map[string]string{"APP_ENV": "production"}))
	if err == nil {
		t.Fatal("LoadFrom() error = nil, want validation error")
	}
	for _, key := range []string{"DATABASE_URL", "REDIS_URL", "FRONTEND_ORIGINS", "JWT_SECRET"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error %q does not mention %s", err, key)
		}
	}
}

func TestLoadFromAcceptsSecureProductionConfiguration(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":          "production",
		"DATABASE_URL":     "postgres://aibos:secret@db.example.com:5432/aibos?sslmode=verify-full",
		"REDIS_URL":        "rediss://:secret@redis.example.com:6379/0",
		"FRONTEND_ORIGINS": "https://app.example.com,https://admin.example.com",
		"JWT_SECRET":       "a-secure-production-jwt-secret-key-32-chars-long",
		"DB_POOL_MIN":      "4",
		"DB_POOL_MAX":      "40",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() error = %v", err)
	}
	if cfg.Postgres.PoolMin != 4 || cfg.Postgres.PoolMax != 40 {
		t.Fatalf("pool bounds = %d/%d, want 4/40", cfg.Postgres.PoolMin, cfg.Postgres.PoolMax)
	}
	if len(cfg.HTTP.FrontendOrigins) != 2 {
		t.Fatalf("origins = %v, want two entries", cfg.HTTP.FrontendOrigins)
	}
}

func TestLoadFromRejectsUnsafeAndInconsistentValues(t *testing.T) {
	t.Parallel()

	_, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":              "production",
		"DATABASE_URL":         "postgres://aibos:do-not-print@db.example.com:5432/aibos?sslmode=disable",
		"REDIS_URL":            "redis://:do-not-print@redis.example.com:6379/0",
		"FRONTEND_ORIGINS":     "http://app.example.com,*",
		"DB_POOL_MIN":          "10",
		"DB_POOL_MAX":          "5",
		"HTTP_REQUEST_TIMEOUT": "30s",
		"HTTP_WRITE_TIMEOUT":   "10s",
	}))
	if err == nil {
		t.Fatal("LoadFrom() error = nil, want validation error")
	}
	if strings.Contains(err.Error(), "do-not-print") {
		t.Fatalf("validation error leaked a secret: %v", err)
	}
	for _, expected := range []string{
		"DATABASE_URL must require TLS",
		"REDIS_URL must use TLS",
		"FRONTEND_ORIGINS",
		"DB_POOL_MIN must not exceed DB_POOL_MAX",
		"HTTP_REQUEST_TIMEOUT must not exceed HTTP_WRITE_TIMEOUT",
	} {
		if !strings.Contains(err.Error(), expected) {
			t.Errorf("error %q does not contain %q", err, expected)
		}
	}
}

func TestLoadFromParsesDurations(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFrom(mapLookup(map[string]string{"APP_ENV": "local", "DB_HEALTH_TIMEOUT": "750ms"}))
	if err != nil {
		t.Fatalf("LoadFrom() error = %v", err)
	}
	if cfg.Postgres.HealthTimeout != 750*time.Millisecond {
		t.Fatalf("Postgres health timeout = %s, want 750ms", cfg.Postgres.HealthTimeout)
	}
}

func TestLoadFromValidatesAnalyticsAndNotificationSettings(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":                   "local",
		"ANALYTICS_CACHE_TTL":       "30s",
		"NOTIFICATION_HTTP_TIMEOUT": "5s",
		"RESEND_API_KEY":            "re_test_123",
		"EMAIL_FROM":                "Billing <billing@example.com>",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() error = %v", err)
	}
	if cfg.Analytics.CacheTTL != 30*time.Second || cfg.Notification.HTTPTimeout != 5*time.Second {
		t.Fatalf("unexpected durations: analytics=%s notif=%s", cfg.Analytics.CacheTTL, cfg.Notification.HTTPTimeout)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":               "local",
		"ANALYTICS_CACHE_TTL":   "-1s",
		"WHATSAPP_ACCESS_TOKEN": "secret-wa-token",
	}))
	if err == nil || strings.Contains(err.Error(), "secret-wa-token") {
		t.Fatalf("expected error without secret leak, got %v", err)
	}
	if !strings.Contains(err.Error(), "ANALYTICS_CACHE_TTL") || !strings.Contains(err.Error(), "WHATSAPP_PHONE_NUMBER_ID") {
		t.Fatalf("unexpected validation error: %v", err)
	}

	smsCfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":          "staging",
		"DATABASE_URL":     "postgres://u:p@db:5432/aibos?sslmode=require",
		"REDIS_URL":        "redis://cache:6379/0",
		"JWT_SECRET":       "staging-secret-key-at-least-32-chars",
		"FRONTEND_ORIGINS": "https://app.example.com",
		"SMS_ENDPOINT":     "https://sms.example.com/v1/messages/",
		"SMS_API_KEY":      "sms-secret",
		"SMS_FROM":         "AI-BOS",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() with SMS gateway error = %v", err)
	}
	if smsCfg.Notification.SMSEndpoint != "https://sms.example.com/v1/messages" || smsCfg.Notification.SMSFrom != "AI-BOS" {
		t.Fatalf("unexpected SMS config: %+v", smsCfg.Notification)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":     "local",
		"SMS_API_KEY": "secret-sms-key",
	}))
	if err == nil || strings.Contains(err.Error(), "secret-sms-key") || !strings.Contains(err.Error(), "SMS_ENDPOINT") {
		t.Fatalf("expected SMS_ENDPOINT error without secret leak, got %v", err)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":          "production",
		"DATABASE_URL":     "postgres://u:p@db:5432/aibos?sslmode=require",
		"REDIS_URL":        "rediss://:p@redis:6379/0",
		"JWT_SECRET":       "prod-secret-key-at-least-32-characters",
		"FRONTEND_ORIGINS": "https://app.example.com",
		"SMS_ENDPOINT":     "http://sms.example.com/v1/messages",
	}))
	if err == nil || !strings.Contains(err.Error(), "SMS_ENDPOINT must use HTTPS") || !strings.Contains(err.Error(), "SMS_API_KEY") {
		t.Fatalf("expected production HTTPS & API key SMS validation error, got %v", err)
	}
}

func TestLoadFromValidatesAISettings(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":                 "local",
		"OPENAI_API_KEY":          "sk-test-secret",
		"OPENAI_MODEL":            "gpt-4.1-mini",
		"AI_TIMEOUT":              "25s",
		"AI_STREAM_TIMEOUT":       "90s",
		"AI_MONTHLY_ACTION_LIMIT": "50",
		"AI_MAX_TOOL_LOOPS":       "8",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() error = %v", err)
	}
	if cfg.AI.Provider != "openai" || cfg.AI.ActiveModel() != "gpt-4.1-mini" || cfg.AI.StreamTimeout != 90*time.Second || cfg.AI.MonthlyActionLimit != 50 || cfg.AI.MaxToolLoops != 8 {
		t.Fatalf("unexpected AI config: %+v", cfg.AI)
	}

	gemCfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":        "local",
		"GEMINI_API_KEY": "AIza-local-test",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() gemini error = %v", err)
	}
	if gemCfg.AI.Provider != "gemini" || gemCfg.AI.ActiveModel() != "gemini-2.5-flash" {
		t.Fatalf("unexpected Gemini defaults: %+v", gemCfg.AI)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":           "production",
		"DATABASE_URL":      "postgres://aibos:secret@db.example.com:5432/aibos?sslmode=verify-full",
		"REDIS_URL":         "rediss://:secret@redis.example.com:6379/0",
		"FRONTEND_ORIGINS":  "https://app.example.com",
		"JWT_SECRET":        "a-secure-production-jwt-secret-key-32-chars-long",
		"AI_PROVIDER":       "invalid",
		"GEMINI_API_KEY":    "AIza-do-not-print",
		"GEMINI_BASE_URL":   "http://generativelanguage.googleapis.com/v1beta",
		"OPENAI_API_KEY":    "sk-do-not-print",
		"OPENAI_BASE_URL":   "http://api.openai.com/v1",
		"AI_TIMEOUT":        "70s",
		"AI_STREAM_TIMEOUT": "30s",
		"AI_MAX_TOOL_LOOPS": "0",
	}))
	if err == nil || strings.Contains(err.Error(), "sk-do-not-print") || strings.Contains(err.Error(), "AIza-do-not-print") {
		t.Fatalf("expected AI validation error without secret leak, got %v", err)
	}
	for _, want := range []string{"AI_PROVIDER", "GEMINI_BASE_URL", "OPENAI_BASE_URL", "AI_TIMEOUT", "AI_MAX_TOOL_LOOPS"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestLoadFromValidatesRazorpaySettings(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":                         "local",
		"RAZORPAY_KEY_ID":                 "rzp_test_123",
		"RAZORPAY_KEY_SECRET":             "rzp_secret_abc",
		"RAZORPAY_WEBHOOK_SECRET":         "whsec_test_123",
		"RAZORPAY_PRO_PLAN_ID":            "plan_pro_123",
		"RAZORPAY_PREMIUM_PLAN_ID":        "plan_prem_123",
		"RAZORPAY_HTTP_TIMEOUT":           "12s",
		"SUBSCRIPTION_RECONCILE_INTERVAL": "2m",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() razorpay error = %v", err)
	}
	if cfg.Razorpay.KeyID != "rzp_test_123" || cfg.Razorpay.ProPlanID != "plan_pro_123" || cfg.Razorpay.HTTPTimeout != 12*time.Second || cfg.Razorpay.ReconcileInterval != 2*time.Minute {
		t.Fatalf("unexpected Razorpay config: %+v", cfg.Razorpay)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":           "production",
		"DATABASE_URL":      "postgres://aibos:secret@db.example.com:5432/aibos?sslmode=verify-full",
		"REDIS_URL":         "rediss://:secret@redis.example.com:6379/0",
		"FRONTEND_ORIGINS":  "https://app.example.com",
		"JWT_SECRET":        "a-secure-production-jwt-secret-key-32-chars-long",
		"RAZORPAY_KEY_ID":   "rzp_live_123",
		"RAZORPAY_BASE_URL": "http://api.razorpay.com/v1",
	}))
	if err == nil {
		t.Fatal("expected Razorpay validation error")
	}
	for _, want := range []string{"RAZORPAY_KEY_ID and RAZORPAY_KEY_SECRET", "RAZORPAY_BASE_URL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestLoadFromValidatesStorageSettings(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":            "local",
		"STORAGE_PROVIDER":   "s3",
		"STORAGE_ENDPOINT":   "s3.eu-central-003.backblazeb2.com",
		"STORAGE_REGION":     "eu-central-003",
		"STORAGE_BUCKET":     "aibos-files-test",
		"STORAGE_ACCESS_KEY": "b2-key-id",
		"STORAGE_SECRET_KEY": "b2-secret-do-not-leak",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() storage error = %v", err)
	}
	if !cfg.Storage.Enabled() {
		t.Fatalf("expected Storage.Enabled() = true")
	}
	if cfg.Storage.Endpoint != "https://s3.eu-central-003.backblazeb2.com" || cfg.Storage.Region != "eu-central-003" {
		t.Fatalf("unexpected storage endpoint/region: %+v", cfg.Storage)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":             "production",
		"DATABASE_URL":        "postgres://aibos:secret@db.example.com:5432/aibos?sslmode=verify-full",
		"REDIS_URL":           "rediss://:secret@redis.example.com:6379/0",
		"FRONTEND_ORIGINS":    "https://app.example.com",
		"JWT_SECRET":          "a-secure-production-jwt-secret-key-32-chars-long",
		"STORAGE_PROVIDER":    "s3",
		"STORAGE_ENDPOINT":    "http://s3.example.com",
		"STORAGE_ACCESS_KEY":  "ak-do-not-print",
		"STORAGE_SECRET_KEY":  "sk-do-not-print",
		"STORAGE_PRESIGN_TTL": "200h",
	}))
	if err == nil || strings.Contains(err.Error(), "ak-do-not-print") || strings.Contains(err.Error(), "sk-do-not-print") {
		t.Fatalf("expected storage validation error without secret leak, got %v", err)
	}
	for _, want := range []string{"STORAGE_ENDPOINT", "STORAGE_BUCKET", "STORAGE_PRESIGN_TTL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestLoadFromValidatesWorkerCleanupAndObservabilitySettings(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":                   "local",
		"WORKER_CLEANUP_INTERVAL":   "10m",
		"WORKER_CLEANUP_BATCH_SIZE": "250",
		"METRICS_ENABLED":           "false",
		"METRICS_TOKEN":             "metrics-secret-token",
		"WORKER_METRICS_ADDR":       ":9091",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() observability/worker error = %v", err)
	}
	if cfg.Worker.CleanupInterval != 10*time.Minute || cfg.Worker.CleanupBatchSize != 250 {
		t.Fatalf("unexpected worker config: %+v", cfg.Worker)
	}
	if cfg.Observability.MetricsEnabled || cfg.Observability.MetricsToken != "metrics-secret-token" || cfg.Observability.WorkerMetricsAddr != ":9091" {
		t.Fatalf("unexpected observability config: %+v", cfg.Observability)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":                   "local",
		"WORKER_CLEANUP_INTERVAL":   "0s",
		"WORKER_CLEANUP_BATCH_SIZE": "0",
		"METRICS_ENABLED":           "not-a-bool",
	}))
	if err == nil {
		t.Fatal("expected validation error for invalid worker/observability values")
	}
	for _, want := range []string{"WORKER_CLEANUP_INTERVAL", "WORKER_CLEANUP_BATCH_SIZE", "METRICS_ENABLED"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

func TestLoadFromValidatesEmailProviderAndProductionDomain(t *testing.T) {
	t.Parallel()

	smtpCfg, err := LoadFrom(mapLookup(map[string]string{
		"APP_ENV":        "local",
		"EMAIL_PROVIDER": "smtp",
		"SMTP_ADDR":      "localhost:1025",
		"EMAIL_FROM":     "AI-BOS <noreply@aibos.local>",
	}))
	if err != nil {
		t.Fatalf("LoadFrom() local smtp error = %v", err)
	}
	if smtpCfg.Notification.EmailProvider != "smtp" || smtpCfg.Notification.SMTPAddr != "localhost:1025" {
		t.Fatalf("unexpected smtp config: %+v", smtpCfg.Notification)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":        "local",
		"EMAIL_PROVIDER": "smtp",
	}))
	if err == nil || !strings.Contains(err.Error(), "SMTP_ADDR is required") {
		t.Fatalf("expected SMTP_ADDR required error, got %v", err)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":          "production",
		"DATABASE_URL":     "postgres://u:p@db:5432/aibos?sslmode=require",
		"REDIS_URL":        "rediss://:p@redis:6379/0",
		"JWT_SECRET":       "prod-secret-key-at-least-32-characters",
		"FRONTEND_ORIGINS": "https://app.example.com",
		"RESEND_API_KEY":   "re_prod_secret",
		"EMAIL_FROM":       "AI-BOS <onboarding@resend.dev>",
	}))
	if err == nil || !strings.Contains(err.Error(), "EMAIL_FROM must use a verified non-sandbox domain in production") {
		t.Fatalf("expected production sandbox EMAIL_FROM rejection, got %v", err)
	}

	_, err = LoadFrom(mapLookup(map[string]string{
		"APP_ENV":          "production",
		"DATABASE_URL":     "postgres://u:p@db:5432/aibos?sslmode=require",
		"REDIS_URL":        "rediss://:p@redis:6379/0",
		"JWT_SECRET":       "prod-secret-key-at-least-32-characters",
		"FRONTEND_ORIGINS": "https://app.example.com",
		"EMAIL_PROVIDER":   "smtp",
		"SMTP_ADDR":        "mailpit:1025",
		"EMAIL_FROM":       "AI-BOS <noreply@yourstore.in>",
	}))
	if err == nil || !strings.Contains(err.Error(), "SMTP email transport is not permitted in production") {
		t.Fatalf("expected production SMTP rejection, got %v", err)
	}
}

func mapLookup(values map[string]string) LookupFunc {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}
