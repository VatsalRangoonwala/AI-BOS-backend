package config

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Environment string

const (
	EnvironmentLocal      Environment = "local"
	EnvironmentTest       Environment = "test"
	EnvironmentStaging    Environment = "staging"
	EnvironmentProduction Environment = "production"
)

type Config struct {
	App           AppConfig
	HTTP          HTTPConfig
	Postgres      PostgresConfig
	Redis         RedisConfig
	Worker        WorkerConfig
	Auth          AuthConfig
	Analytics     AnalyticsConfig
	Notification  NotificationConfig
	AI            AIConfig
	Razorpay      RazorpayConfig
	Storage       StorageConfig
	Observability ObservabilityConfig
}

type ObservabilityConfig struct {
	MetricsEnabled    bool
	MetricsToken      string
	WorkerMetricsAddr string
}

type StorageConfig struct {
	Provider    string
	Endpoint    string
	Region      string
	Bucket      string
	AccessKey   string
	SecretKey   string
	HTTPTimeout time.Duration
	PresignTTL  time.Duration
}

func (c StorageConfig) Enabled() bool {
	return strings.EqualFold(strings.TrimSpace(c.Provider), "s3") &&
		strings.TrimSpace(c.Endpoint) != "" &&
		strings.TrimSpace(c.Bucket) != "" &&
		strings.TrimSpace(c.AccessKey) != "" &&
		strings.TrimSpace(c.SecretKey) != ""
}

type RazorpayConfig struct {
	KeyID             string
	KeySecret         string
	WebhookSecret     string
	BaseURL           string
	HTTPTimeout       time.Duration
	ReconcileInterval time.Duration
	ProPlanID         string
	PremiumPlanID     string
}

type AIConfig struct {
	Provider                string
	ModelOverride           string
	GeminiAPIKey            string
	GeminiBaseURL           string
	GeminiModel             string
	OpenAIAPIKey            string
	OpenAIBaseURL           string
	OpenAIModel             string
	RequestTimeout          time.Duration
	StreamTimeout           time.Duration
	MaxToolLoops            int
	ConfirmationTTL         time.Duration
	MonthlyActionLimit      int
	ProMonthlyActionLimit   int
	PremiumMonthlyLimit     int
	MonthlyCostCapMicros    int64
	CircuitBreakerThreshold int
	CircuitBreakerCooldown  time.Duration
	RateLimitPerMinute      int64
}

func (c AIConfig) ActiveModel() string {
	if trimmed := strings.TrimSpace(c.ModelOverride); trimmed != "" {
		return trimmed
	}
	if strings.EqualFold(strings.TrimSpace(c.Provider), "openai") {
		if trimmed := strings.TrimSpace(c.OpenAIModel); trimmed != "" {
			return trimmed
		}
		return "gpt-4.1-mini"
	}
	if trimmed := strings.TrimSpace(c.GeminiModel); trimmed != "" {
		return trimmed
	}
	return "gemini-2.5-flash"
}

type AnalyticsConfig struct {
	CacheTTL time.Duration
}

type NotificationConfig struct {
	EmailProvider         string
	ResendAPIKey          string
	ResendBaseURL         string
	EmailFrom             string
	SMTPAddr              string
	SMTPUsername          string
	SMTPPassword          string
	WhatsAppAccessToken   string
	WhatsAppPhoneNumberID string
	WhatsAppBaseURL       string
	SMSEndpoint           string
	SMSAPIKey             string
	SMSFrom               string
	HTTPTimeout           time.Duration
}

type AuthConfig struct {
	JWTSecret       []byte
	AccessTokenTTL  time.Duration
	RefreshTokenTTL time.Duration
}

type AppConfig struct {
	Environment Environment
	LogLevel    string
}

type HTTPConfig struct {
	Addr              string
	FrontendOrigins   []string
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	RequestTimeout    time.Duration
	ShutdownTimeout   time.Duration
	MaxBodyBytes      int64
}

type PostgresConfig struct {
	URL             string
	PoolMax         int32
	PoolMin         int32
	ConnectTimeout  time.Duration
	HealthTimeout   time.Duration
	MaxConnLifetime time.Duration
	MaxConnIdleTime time.Duration
}

type RedisConfig struct {
	URL           string
	DialTimeout   time.Duration
	ReadTimeout   time.Duration
	WriteTimeout  time.Duration
	HealthTimeout time.Duration
}

type WorkerConfig struct {
	HealthInterval   time.Duration
	CleanupInterval  time.Duration
	CleanupBatchSize int
}

type LookupFunc func(string) (string, bool)

func Load() (Config, error) {
	return LoadFrom(os.LookupEnv)
}

func LoadFrom(lookup LookupFunc) (Config, error) {
	var validationErrors []error

	environmentValue, ok := lookup("APP_ENV")
	if !ok || strings.TrimSpace(environmentValue) == "" {
		return Config{}, fmt.Errorf("APP_ENV is required")
	}
	environment, err := parseEnvironment(environmentValue)
	if err != nil {
		return Config{}, err
	}

	databaseURL := requiredOutsideLocal(
		lookup,
		"DATABASE_URL",
		"postgres://aibos:aibos_local@localhost:5432/aibos?sslmode=disable",
		environment,
		&validationErrors,
	)
	redisURL := requiredOutsideLocal(
		lookup,
		"REDIS_URL",
		"redis://localhost:6379/0",
		environment,
		&validationErrors,
	)
	originsValue := requiredOutsideLocal(
		lookup,
		"FRONTEND_ORIGINS",
		"http://localhost:3000",
		environment,
		&validationErrors,
	)
	jwtSecretValue := requiredOutsideLocal(
		lookup,
		"JWT_SECRET",
		"aibos-local-development-secret-key-32b-min",
		environment,
		&validationErrors,
	)
	if environment == EnvironmentProduction && (len(jwtSecretValue) < 32 || jwtSecretValue == "aibos-local-development-secret-key-32b-min") {
		validationErrors = append(validationErrors, fmt.Errorf("JWT_SECRET must be at least 32 characters in production"))
	}

	cfg := Config{
		App: AppConfig{
			Environment: environment,
			LogLevel:    valueOrDefault(lookup, "LOG_LEVEL", "info"),
		},
		HTTP: HTTPConfig{
			Addr:              valueOrDefault(lookup, "HTTP_ADDR", ":8080"),
			FrontendOrigins:   parseOrigins(originsValue, environment, &validationErrors),
			ReadHeaderTimeout: parseDuration(lookup, "HTTP_READ_HEADER_TIMEOUT", "5s", &validationErrors),
			ReadTimeout:       parseDuration(lookup, "HTTP_READ_TIMEOUT", "15s", &validationErrors),
			WriteTimeout:      parseDuration(lookup, "HTTP_WRITE_TIMEOUT", "20s", &validationErrors),
			IdleTimeout:       parseDuration(lookup, "HTTP_IDLE_TIMEOUT", "60s", &validationErrors),
			RequestTimeout:    parseDuration(lookup, "HTTP_REQUEST_TIMEOUT", "15s", &validationErrors),
			ShutdownTimeout:   parseDuration(lookup, "HTTP_SHUTDOWN_TIMEOUT", "15s", &validationErrors),
			MaxBodyBytes:      parseInt64(lookup, "HTTP_MAX_BODY_BYTES", 1<<20, &validationErrors),
		},
		Postgres: PostgresConfig{
			URL:             databaseURL,
			PoolMax:         parseInt32(lookup, "DB_POOL_MAX", 20, &validationErrors),
			PoolMin:         parseInt32(lookup, "DB_POOL_MIN", 2, &validationErrors),
			ConnectTimeout:  parseDuration(lookup, "DB_CONNECT_TIMEOUT", "5s", &validationErrors),
			HealthTimeout:   parseDuration(lookup, "DB_HEALTH_TIMEOUT", "2s", &validationErrors),
			MaxConnLifetime: parseDuration(lookup, "DB_MAX_CONN_LIFETIME", "30m", &validationErrors),
			MaxConnIdleTime: parseDuration(lookup, "DB_MAX_CONN_IDLE_TIME", "5m", &validationErrors),
		},
		Redis: RedisConfig{
			URL:           redisURL,
			DialTimeout:   parseDuration(lookup, "REDIS_DIAL_TIMEOUT", "3s", &validationErrors),
			ReadTimeout:   parseDuration(lookup, "REDIS_READ_TIMEOUT", "2s", &validationErrors),
			WriteTimeout:  parseDuration(lookup, "REDIS_WRITE_TIMEOUT", "2s", &validationErrors),
			HealthTimeout: parseDuration(lookup, "REDIS_HEALTH_TIMEOUT", "2s", &validationErrors),
		},
		Worker: WorkerConfig{
			HealthInterval:   parseDuration(lookup, "WORKER_HEALTH_INTERVAL", "30s", &validationErrors),
			CleanupInterval:  parseDuration(lookup, "WORKER_CLEANUP_INTERVAL", "15m", &validationErrors),
			CleanupBatchSize: int(parseInt32(lookup, "WORKER_CLEANUP_BATCH_SIZE", 500, &validationErrors)),
		},
		Auth: AuthConfig{
			JWTSecret:       []byte(jwtSecretValue),
			AccessTokenTTL:  parseDuration(lookup, "ACCESS_TOKEN_TTL", "15m", &validationErrors),
			RefreshTokenTTL: parseDuration(lookup, "REFRESH_TOKEN_TTL", "168h", &validationErrors),
		},
		Analytics: AnalyticsConfig{
			CacheTTL: parseDuration(lookup, "ANALYTICS_CACHE_TTL", "15s", &validationErrors),
		},
		Notification: NotificationConfig{
			EmailProvider:         strings.ToLower(strings.TrimSpace(valueOrDefault(lookup, "EMAIL_PROVIDER", "auto"))),
			ResendAPIKey:          valueOrDefault(lookup, "RESEND_API_KEY", ""),
			ResendBaseURL:         valueOrDefault(lookup, "RESEND_BASE_URL", "https://api.resend.com"),
			EmailFrom:             valueOrDefault(lookup, "EMAIL_FROM", "AI-BOS <noreply@aibos.local>"),
			SMTPAddr:              strings.TrimSpace(valueOrDefault(lookup, "SMTP_ADDR", "")),
			SMTPUsername:          strings.TrimSpace(valueOrDefault(lookup, "SMTP_USERNAME", "")),
			SMTPPassword:          valueOrDefault(lookup, "SMTP_PASSWORD", ""),
			WhatsAppAccessToken:   valueOrDefault(lookup, "WHATSAPP_ACCESS_TOKEN", ""),
			WhatsAppPhoneNumberID: valueOrDefault(lookup, "WHATSAPP_PHONE_NUMBER_ID", ""),
			WhatsAppBaseURL:       valueOrDefault(lookup, "WHATSAPP_BASE_URL", "https://graph.facebook.com/v21.0"),
			SMSEndpoint:           strings.TrimRight(valueOrDefault(lookup, "SMS_ENDPOINT", ""), "/"),
			SMSAPIKey:             valueOrDefault(lookup, "SMS_API_KEY", ""),
			SMSFrom:               valueOrDefault(lookup, "SMS_FROM", ""),
			HTTPTimeout:           parseDuration(lookup, "NOTIFICATION_HTTP_TIMEOUT", "10s", &validationErrors),
		},
		AI: func() AIConfig {
			geminiKey := valueOrDefault(lookup, "GEMINI_API_KEY", "")
			openAIKey := valueOrDefault(lookup, "OPENAI_API_KEY", "")
			rawProvider, hasProvider := lookup("AI_PROVIDER")
			provider := strings.ToLower(strings.TrimSpace(rawProvider))
			if !hasProvider || provider == "" {
				if geminiKey == "" && openAIKey != "" {
					provider = "openai"
				} else {
					provider = "gemini"
				}
			}
			return AIConfig{
				Provider:                provider,
				ModelOverride:           valueOrDefault(lookup, "AI_MODEL", ""),
				GeminiAPIKey:            geminiKey,
				GeminiBaseURL:           strings.TrimRight(valueOrDefault(lookup, "GEMINI_BASE_URL", "https://generativelanguage.googleapis.com/v1beta"), "/"),
				GeminiModel:             valueOrDefault(lookup, "GEMINI_MODEL", "gemini-2.5-flash"),
				OpenAIAPIKey:            openAIKey,
				OpenAIBaseURL:           strings.TrimRight(valueOrDefault(lookup, "OPENAI_BASE_URL", "https://api.openai.com/v1"), "/"),
				OpenAIModel:             valueOrDefault(lookup, "OPENAI_MODEL", "gpt-4.1-mini"),
				RequestTimeout:          parseDuration(lookup, "AI_TIMEOUT", "20s", &validationErrors),
				StreamTimeout:           parseDuration(lookup, "AI_STREAM_TIMEOUT", "60s", &validationErrors),
				MaxToolLoops:            int(parseInt32(lookup, "AI_MAX_TOOL_LOOPS", 6, &validationErrors)),
				ConfirmationTTL:         parseDuration(lookup, "AI_CONFIRMATION_TTL", "15m", &validationErrors),
				MonthlyActionLimit:      int(parseInt32(lookup, "AI_MONTHLY_ACTION_LIMIT", 25, &validationErrors)),
				ProMonthlyActionLimit:   int(parseInt32(lookup, "AI_PRO_MONTHLY_ACTION_LIMIT", 200, &validationErrors)),
				PremiumMonthlyLimit:     int(parseInt32(lookup, "AI_PREMIUM_MONTHLY_ACTION_LIMIT", 1000, &validationErrors)),
				MonthlyCostCapMicros:    parseInt64(lookup, "AI_MONTHLY_COST_CAP_MICROS", 0, &validationErrors),
				CircuitBreakerThreshold: int(parseInt32(lookup, "AI_CIRCUIT_BREAKER_THRESHOLD", 5, &validationErrors)),
				CircuitBreakerCooldown:  parseDuration(lookup, "AI_CIRCUIT_BREAKER_COOLDOWN", "60s", &validationErrors),
				RateLimitPerMinute:      parseInt64(lookup, "AI_RATE_LIMIT_PER_MINUTE", 20, &validationErrors),
			}
		}(),
		Razorpay: RazorpayConfig{
			KeyID:             valueOrDefault(lookup, "RAZORPAY_KEY_ID", ""),
			KeySecret:         valueOrDefault(lookup, "RAZORPAY_KEY_SECRET", ""),
			WebhookSecret:     valueOrDefault(lookup, "RAZORPAY_WEBHOOK_SECRET", ""),
			BaseURL:           strings.TrimRight(valueOrDefault(lookup, "RAZORPAY_BASE_URL", "https://api.razorpay.com/v1"), "/"),
			HTTPTimeout:       parseDuration(lookup, "RAZORPAY_HTTP_TIMEOUT", "10s", &validationErrors),
			ReconcileInterval: parseDuration(lookup, "SUBSCRIPTION_RECONCILE_INTERVAL", "5m", &validationErrors),
			ProPlanID:         valueOrDefault(lookup, "RAZORPAY_PRO_PLAN_ID", ""),
			PremiumPlanID:     valueOrDefault(lookup, "RAZORPAY_PREMIUM_PLAN_ID", ""),
		},
		Storage: loadStorageConfig(lookup, &validationErrors),
		Observability: ObservabilityConfig{
			MetricsEnabled:    parseBool(lookup, "METRICS_ENABLED", true, &validationErrors),
			MetricsToken:      valueOrDefault(lookup, "METRICS_TOKEN", ""),
			WorkerMetricsAddr: valueOrDefault(lookup, "WORKER_METRICS_ADDR", ""),
		},
	}

	validate(&cfg, &validationErrors)
	if len(validationErrors) > 0 {
		return Config{}, errors.Join(validationErrors...)
	}

	return cfg, nil
}

func parseEnvironment(value string) (Environment, error) {
	environment := Environment(strings.ToLower(strings.TrimSpace(value)))
	switch environment {
	case EnvironmentLocal, EnvironmentTest, EnvironmentStaging, EnvironmentProduction:
		return environment, nil
	default:
		return "", fmt.Errorf("APP_ENV must be one of local, test, staging, production")
	}
}

func requiredOutsideLocal(
	lookup LookupFunc,
	key string,
	localDefault string,
	environment Environment,
	validationErrors *[]error,
) string {
	if value, ok := lookup(key); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	if environment == EnvironmentLocal {
		return localDefault
	}
	*validationErrors = append(*validationErrors, fmt.Errorf("%s is required when APP_ENV is %s", key, environment))
	return ""
}

func valueOrDefault(lookup LookupFunc, key, fallback string) string {
	if value, ok := lookup(key); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}

func parseDuration(lookup LookupFunc, key, fallback string, validationErrors *[]error) time.Duration {
	value := valueOrDefault(lookup, key, fallback)
	duration, err := time.ParseDuration(value)
	if err != nil {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must be a valid duration", key))
		return 0
	}
	return duration
}

func parseInt32(lookup LookupFunc, key string, fallback int32, validationErrors *[]error) int32 {
	value, ok := lookup(key)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
	if err != nil {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must be a valid 32-bit integer", key))
		return 0
	}
	return int32(parsed)
}

func parseInt64(lookup LookupFunc, key string, fallback int64, validationErrors *[]error) int64 {
	value, ok := lookup(key)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must be a valid integer", key))
		return 0
	}
	return parsed
}

func parseBool(lookup LookupFunc, key string, fallback bool, validationErrors *[]error) bool {
	value, ok := lookup(key)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must be a valid boolean", key))
		return fallback
	}
	return parsed
}

func parseOrigins(value string, environment Environment, validationErrors *[]error) []string {
	if value == "" {
		return nil
	}

	seen := make(map[string]struct{})
	origins := make([]string, 0)
	for rawOrigin := range strings.SplitSeq(value, ",") {
		origin := strings.TrimSpace(rawOrigin)
		if origin == "" {
			continue
		}
		if origin == "*" {
			*validationErrors = append(*validationErrors, fmt.Errorf("FRONTEND_ORIGINS must not contain a wildcard"))
			continue
		}
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
			*validationErrors = append(*validationErrors, fmt.Errorf("FRONTEND_ORIGINS entries must be absolute HTTP origins without paths"))
			continue
		}
		if environment == EnvironmentProduction && parsed.Scheme != "https" {
			*validationErrors = append(*validationErrors, fmt.Errorf("FRONTEND_ORIGINS entries must use HTTPS in production"))
			continue
		}
		if _, ok := seen[origin]; ok {
			continue
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	return origins
}

func validate(cfg *Config, validationErrors *[]error) {
	if cfg.App.LogLevel != "debug" && cfg.App.LogLevel != "info" && cfg.App.LogLevel != "warn" && cfg.App.LogLevel != "error" {
		*validationErrors = append(*validationErrors, fmt.Errorf("LOG_LEVEL must be one of debug, info, warn, error"))
	}
	if cfg.HTTP.Addr == "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("HTTP_ADDR must not be empty"))
	}
	if len(cfg.HTTP.FrontendOrigins) == 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("FRONTEND_ORIGINS must contain at least one origin"))
	}
	positiveDuration("HTTP_READ_HEADER_TIMEOUT", cfg.HTTP.ReadHeaderTimeout, validationErrors)
	positiveDuration("HTTP_READ_TIMEOUT", cfg.HTTP.ReadTimeout, validationErrors)
	positiveDuration("HTTP_WRITE_TIMEOUT", cfg.HTTP.WriteTimeout, validationErrors)
	positiveDuration("HTTP_IDLE_TIMEOUT", cfg.HTTP.IdleTimeout, validationErrors)
	positiveDuration("HTTP_REQUEST_TIMEOUT", cfg.HTTP.RequestTimeout, validationErrors)
	positiveDuration("HTTP_SHUTDOWN_TIMEOUT", cfg.HTTP.ShutdownTimeout, validationErrors)
	positiveDuration("DB_CONNECT_TIMEOUT", cfg.Postgres.ConnectTimeout, validationErrors)
	positiveDuration("DB_HEALTH_TIMEOUT", cfg.Postgres.HealthTimeout, validationErrors)
	positiveDuration("DB_MAX_CONN_LIFETIME", cfg.Postgres.MaxConnLifetime, validationErrors)
	positiveDuration("DB_MAX_CONN_IDLE_TIME", cfg.Postgres.MaxConnIdleTime, validationErrors)
	positiveDuration("REDIS_DIAL_TIMEOUT", cfg.Redis.DialTimeout, validationErrors)
	positiveDuration("REDIS_READ_TIMEOUT", cfg.Redis.ReadTimeout, validationErrors)
	positiveDuration("REDIS_WRITE_TIMEOUT", cfg.Redis.WriteTimeout, validationErrors)
	positiveDuration("REDIS_HEALTH_TIMEOUT", cfg.Redis.HealthTimeout, validationErrors)
	positiveDuration("WORKER_HEALTH_INTERVAL", cfg.Worker.HealthInterval, validationErrors)
	positiveDuration("WORKER_CLEANUP_INTERVAL", cfg.Worker.CleanupInterval, validationErrors)
	if cfg.Worker.CleanupBatchSize <= 0 || cfg.Worker.CleanupBatchSize > 10000 {
		*validationErrors = append(*validationErrors, fmt.Errorf("WORKER_CLEANUP_BATCH_SIZE must be between 1 and 10000"))
	}
	positiveDuration("NOTIFICATION_HTTP_TIMEOUT", cfg.Notification.HTTPTimeout, validationErrors)
	if cfg.Analytics.CacheTTL < 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("ANALYTICS_CACHE_TTL must not be negative"))
	}
	validateHTTPURL("RESEND_BASE_URL", cfg.Notification.ResendBaseURL, cfg.App.Environment, validationErrors)
	validateHTTPURL("WHATSAPP_BASE_URL", cfg.Notification.WhatsAppBaseURL, cfg.App.Environment, validationErrors)
	if cfg.AI.Provider != "gemini" && cfg.AI.Provider != "openai" {
		*validationErrors = append(*validationErrors, fmt.Errorf("AI_PROVIDER must be one of gemini, openai"))
	}
	validateHTTPURL("GEMINI_BASE_URL", cfg.AI.GeminiBaseURL, cfg.App.Environment, validationErrors)
	validateHTTPURL("OPENAI_BASE_URL", cfg.AI.OpenAIBaseURL, cfg.App.Environment, validationErrors)
	if strings.TrimSpace(cfg.AI.GeminiModel) == "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("GEMINI_MODEL must not be empty"))
	}
	if strings.TrimSpace(cfg.AI.OpenAIModel) == "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("OPENAI_MODEL must not be empty"))
	}
	positiveDuration("AI_TIMEOUT", cfg.AI.RequestTimeout, validationErrors)
	positiveDuration("AI_STREAM_TIMEOUT", cfg.AI.StreamTimeout, validationErrors)
	positiveDuration("AI_CONFIRMATION_TTL", cfg.AI.ConfirmationTTL, validationErrors)
	positiveDuration("AI_CIRCUIT_BREAKER_COOLDOWN", cfg.AI.CircuitBreakerCooldown, validationErrors)
	if cfg.AI.MaxToolLoops <= 0 || cfg.AI.MaxToolLoops > 20 {
		*validationErrors = append(*validationErrors, fmt.Errorf("AI_MAX_TOOL_LOOPS must be between 1 and 20"))
	}
	if cfg.AI.MonthlyActionLimit < 0 || cfg.AI.ProMonthlyActionLimit < 0 || cfg.AI.PremiumMonthlyLimit < 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("AI monthly action limits must not be negative"))
	}
	if cfg.AI.MonthlyCostCapMicros < 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("AI_MONTHLY_COST_CAP_MICROS must not be negative"))
	}
	if cfg.AI.CircuitBreakerThreshold <= 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("AI_CIRCUIT_BREAKER_THRESHOLD must be greater than zero"))
	}
	if cfg.AI.RateLimitPerMinute <= 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("AI_RATE_LIMIT_PER_MINUTE must be greater than zero"))
	}
	if cfg.AI.RequestTimeout > cfg.AI.StreamTimeout {
		*validationErrors = append(*validationErrors, fmt.Errorf("AI_TIMEOUT must not exceed AI_STREAM_TIMEOUT"))
	}
	validateEmailConfig(cfg.Notification, cfg.App.Environment, validationErrors)
	if (cfg.Notification.WhatsAppAccessToken != "") != (cfg.Notification.WhatsAppPhoneNumberID != "") {
		*validationErrors = append(*validationErrors, fmt.Errorf("WHATSAPP_ACCESS_TOKEN and WHATSAPP_PHONE_NUMBER_ID must be configured together"))
	}
	if cfg.Notification.SMSEndpoint != "" {
		validateHTTPURL("SMS_ENDPOINT", cfg.Notification.SMSEndpoint, cfg.App.Environment, validationErrors)
		if cfg.App.Environment == EnvironmentProduction && cfg.Notification.SMSAPIKey == "" {
			*validationErrors = append(*validationErrors, fmt.Errorf("SMS_API_KEY is required when SMS_ENDPOINT is configured in production"))
		}
	} else if cfg.Notification.SMSAPIKey != "" || cfg.Notification.SMSFrom != "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("SMS_ENDPOINT is required when SMS_API_KEY or SMS_FROM is set"))
	}
	validateHTTPURL("RAZORPAY_BASE_URL", cfg.Razorpay.BaseURL, cfg.App.Environment, validationErrors)
	positiveDuration("RAZORPAY_HTTP_TIMEOUT", cfg.Razorpay.HTTPTimeout, validationErrors)
	positiveDuration("SUBSCRIPTION_RECONCILE_INTERVAL", cfg.Razorpay.ReconcileInterval, validationErrors)
	if (cfg.Razorpay.KeyID != "") != (cfg.Razorpay.KeySecret != "") {
		*validationErrors = append(*validationErrors, fmt.Errorf("RAZORPAY_KEY_ID and RAZORPAY_KEY_SECRET must be configured together"))
	}
	validateStorage(&cfg.Storage, cfg.App.Environment, validationErrors)

	if cfg.HTTP.MaxBodyBytes <= 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("HTTP_MAX_BODY_BYTES must be greater than zero"))
	}
	if cfg.Postgres.PoolMax <= 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("DB_POOL_MAX must be greater than zero"))
	}
	if cfg.Postgres.PoolMin < 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("DB_POOL_MIN must not be negative"))
	}
	if cfg.Postgres.PoolMin > cfg.Postgres.PoolMax {
		*validationErrors = append(*validationErrors, fmt.Errorf("DB_POOL_MIN must not exceed DB_POOL_MAX"))
	}
	if cfg.HTTP.RequestTimeout > cfg.HTTP.WriteTimeout {
		*validationErrors = append(*validationErrors, fmt.Errorf("HTTP_REQUEST_TIMEOUT must not exceed HTTP_WRITE_TIMEOUT"))
	}

	validateDependencyURL("DATABASE_URL", cfg.Postgres.URL, "postgres", cfg.App.Environment, validationErrors)
	validateDependencyURL("REDIS_URL", cfg.Redis.URL, "redis", cfg.App.Environment, validationErrors)
}

func positiveDuration(key string, value time.Duration, validationErrors *[]error) {
	if value <= 0 {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must be greater than zero", key))
	}
}

func validateDependencyURL(key, value, dependency string, environment Environment, validationErrors *[]error) {
	if value == "" {
		return
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must be a valid connection URL", key))
		return
	}

	switch dependency {
	case "postgres":
		if parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
			*validationErrors = append(*validationErrors, fmt.Errorf("DATABASE_URL must use postgres or postgresql scheme"))
			return
		}
		if environment == EnvironmentProduction {
			sslMode := parsed.Query().Get("sslmode")
			if sslMode != "require" && sslMode != "verify-ca" && sslMode != "verify-full" {
				*validationErrors = append(*validationErrors, fmt.Errorf("DATABASE_URL must require TLS in production"))
			}
		}
	case "redis":
		if parsed.Scheme != "redis" && parsed.Scheme != "rediss" {
			*validationErrors = append(*validationErrors, fmt.Errorf("REDIS_URL must use redis or rediss scheme"))
			return
		}
		if environment == EnvironmentProduction && parsed.Scheme != "rediss" {
			*validationErrors = append(*validationErrors, fmt.Errorf("REDIS_URL must use TLS in production"))
		}
	}
}

func validateHTTPURL(key, value string, environment Environment, validationErrors *[]error) {
	if value == "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must not be empty", key))
		return
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must be a valid HTTP/HTTPS URL", key))
		return
	}
	if environment == EnvironmentProduction && parsed.Scheme != "https" {
		*validationErrors = append(*validationErrors, fmt.Errorf("%s must use HTTPS in production", key))
	}
}

func firstNonEmpty(lookup LookupFunc, keys ...string) string {
	for _, k := range keys {
		if v, ok := lookup(k); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func normalizeStorageEndpoint(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		return "https://" + trimmed
	}
	return trimmed
}

func loadStorageConfig(lookup LookupFunc, validationErrors *[]error) StorageConfig {
	endpoint := normalizeStorageEndpoint(firstNonEmpty(lookup, "STORAGE_ENDPOINT", "R2_ENDPOINT"))
	bucket := firstNonEmpty(lookup, "STORAGE_BUCKET", "R2_BUCKET")
	accessKey := firstNonEmpty(lookup, "STORAGE_ACCESS_KEY", "R2_ACCESS_KEY")
	secretKey := firstNonEmpty(lookup, "STORAGE_SECRET_KEY", "R2_SECRET_KEY")
	region := firstNonEmpty(lookup, "STORAGE_REGION", "R2_REGION")
	if region == "" {
		region = "auto"
	}
	provider := strings.ToLower(firstNonEmpty(lookup, "STORAGE_PROVIDER"))
	if provider == "" {
		if endpoint != "" || bucket != "" || accessKey != "" || secretKey != "" {
			provider = "s3"
		} else {
			provider = "local"
		}
	}
	return StorageConfig{
		Provider:    provider,
		Endpoint:    endpoint,
		Region:      region,
		Bucket:      bucket,
		AccessKey:   accessKey,
		SecretKey:   secretKey,
		HTTPTimeout: parseDuration(lookup, "STORAGE_HTTP_TIMEOUT", "15s", validationErrors),
		PresignTTL:  parseDuration(lookup, "STORAGE_PRESIGN_TTL", "15m", validationErrors),
	}
}

func validateStorage(cfg *StorageConfig, environment Environment, validationErrors *[]error) {
	if cfg.Provider != "local" && cfg.Provider != "s3" {
		*validationErrors = append(*validationErrors, fmt.Errorf("STORAGE_PROVIDER must be one of local, s3"))
	}
	positiveDuration("STORAGE_HTTP_TIMEOUT", cfg.HTTPTimeout, validationErrors)
	positiveDuration("STORAGE_PRESIGN_TTL", cfg.PresignTTL, validationErrors)
	if cfg.PresignTTL > 7*24*time.Hour {
		*validationErrors = append(*validationErrors, fmt.Errorf("STORAGE_PRESIGN_TTL must not exceed 168h"))
	}

	anySet := cfg.Endpoint != "" || cfg.Bucket != "" || cfg.AccessKey != "" || cfg.SecretKey != ""
	if cfg.Provider == "s3" || anySet {
		if cfg.Endpoint == "" {
			*validationErrors = append(*validationErrors, fmt.Errorf("STORAGE_ENDPOINT is required when S3 storage is enabled"))
		} else {
			validateHTTPURL("STORAGE_ENDPOINT", cfg.Endpoint, environment, validationErrors)
		}
		if cfg.Region == "" {
			*validationErrors = append(*validationErrors, fmt.Errorf("STORAGE_REGION must not be empty"))
		}
		if cfg.Bucket == "" {
			*validationErrors = append(*validationErrors, fmt.Errorf("STORAGE_BUCKET is required when S3 storage is enabled"))
		}
		if cfg.AccessKey == "" {
			*validationErrors = append(*validationErrors, fmt.Errorf("STORAGE_ACCESS_KEY is required when S3 storage is enabled"))
		}
		if cfg.SecretKey == "" {
			*validationErrors = append(*validationErrors, fmt.Errorf("STORAGE_SECRET_KEY is required when S3 storage is enabled"))
		}
	}
}

func validateEmailConfig(cfg NotificationConfig, environment Environment, validationErrors *[]error) {
	switch cfg.EmailProvider {
	case "", "auto", "resend", "smtp":
	default:
		*validationErrors = append(*validationErrors, fmt.Errorf("EMAIL_PROVIDER must be one of auto, resend, smtp"))
	}

	if cfg.SMTPAddr != "" {
		host, port, err := net.SplitHostPort(cfg.SMTPAddr)
		if err != nil || strings.TrimSpace(host) == "" || strings.TrimSpace(port) == "" {
			*validationErrors = append(*validationErrors, fmt.Errorf("SMTP_ADDR must be a valid host:port address"))
		}
	}

	if cfg.EmailProvider == "resend" && strings.TrimSpace(cfg.ResendAPIKey) == "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("RESEND_API_KEY is required when EMAIL_PROVIDER=resend"))
	}
	if cfg.EmailProvider == "smtp" && strings.TrimSpace(cfg.SMTPAddr) == "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("SMTP_ADDR is required when EMAIL_PROVIDER=smtp"))
	}
	if environment == EnvironmentProduction && (cfg.EmailProvider == "smtp" || cfg.SMTPAddr != "") {
		*validationErrors = append(*validationErrors, fmt.Errorf("SMTP email transport is not permitted in production; configure Resend"))
	}

	activeEmailTransport := strings.TrimSpace(cfg.ResendAPIKey) != "" || strings.TrimSpace(cfg.SMTPAddr) != "" || cfg.EmailProvider == "resend" || cfg.EmailProvider == "smtp"
	if !activeEmailTransport {
		return
	}

	from := strings.TrimSpace(cfg.EmailFrom)
	if from == "" {
		*validationErrors = append(*validationErrors, fmt.Errorf("EMAIL_FROM must not be empty when an email provider is configured"))
		return
	}
	parsedFrom, err := mail.ParseAddress(from)
	if err != nil || !strings.Contains(parsedFrom.Address, "@") {
		*validationErrors = append(*validationErrors, fmt.Errorf("EMAIL_FROM must be a valid email sender address"))
		return
	}

	if environment == EnvironmentProduction && strings.TrimSpace(cfg.ResendAPIKey) != "" {
		parts := strings.SplitN(strings.ToLower(strings.TrimSpace(parsedFrom.Address)), "@", 2)
		domain := ""
		if len(parts) == 2 {
			domain = parts[1]
		}
		if domain == "" || domain == "localhost" || domain == "aibos.local" || strings.HasSuffix(domain, ".local") || domain == "resend.dev" || domain == "example.com" {
			*validationErrors = append(*validationErrors, fmt.Errorf("EMAIL_FROM must use a verified non-sandbox domain in production"))
		}
	}
}
