package assistant

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/config"
	"github.com/redis/go-redis/v9"
)

// PlanQuota resolves the active plan and monthly assistant allowances for a business.
type PlanQuota struct {
	PlanKey       string
	ActionLimit   int
	CostCapMicros int64
}

type QuotaResolver interface {
	ResolveQuota(ctx context.Context, businessID string) PlanQuota
}

type StaticQuotaResolver struct {
	freeLimit     int
	proLimit      int
	premiumLimit  int
	costCapMicros int64
}

func NewStaticQuotaResolver(cfg config.AIConfig) StaticQuotaResolver {
	return StaticQuotaResolver{
		freeLimit:     cfg.MonthlyActionLimit,
		proLimit:      cfg.ProMonthlyActionLimit,
		premiumLimit:  cfg.PremiumMonthlyLimit,
		costCapMicros: cfg.MonthlyCostCapMicros,
	}
}

func (r StaticQuotaResolver) ResolveQuota(_ context.Context, _ string) PlanQuota {
	limit := r.freeLimit
	if limit < 0 {
		limit = 0
	}
	return PlanQuota{
		PlanKey:       "free",
		ActionLimit:   limit,
		CostCapMicros: r.costCapMicros,
	}
}

func (r StaticQuotaResolver) LimitForPlan(planKey string) int {
	switch strings.ToLower(strings.TrimSpace(planKey)) {
	case "pro":
		return r.proLimit
	case "premium":
		return r.premiumLimit
	default:
		return r.freeLimit
	}
}

// CircuitBreaker guards downstream AI provider calls when repeated errors occur.
type CircuitBreaker struct {
	threshold int
	cooldown  time.Duration
	redis     *redis.Client

	mu          sync.Mutex
	failures    int
	openUntil   time.Time
	nowProvider func() time.Time
}

func NewCircuitBreaker(threshold int, cooldown time.Duration, redisClient *redis.Client) *CircuitBreaker {
	if threshold <= 0 {
		threshold = 5
	}
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	return &CircuitBreaker{
		threshold:   threshold,
		cooldown:    cooldown,
		redis:       redisClient,
		nowProvider: func() time.Time { return time.Now().UTC() },
	}
}

func (cb *CircuitBreaker) IsOpen(ctx context.Context) bool {
	if cb == nil {
		return false
	}
	if cb.redis != nil {
		if val, err := cb.redis.Get(ctx, "assistant:circuit:open").Result(); err == nil && val == "1" {
			return true
		}
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.openUntil.IsZero() {
		return false
	}
	if cb.nowProvider().After(cb.openUntil) {
		cb.openUntil = time.Time{}
		cb.failures = 0
		return false
	}
	return true
}

func (cb *CircuitBreaker) RecordSuccess(ctx context.Context) {
	if cb == nil {
		return
	}
	if cb.redis != nil {
		_ = cb.redis.Del(ctx, "assistant:circuit:failures", "assistant:circuit:open").Err()
	}
	cb.mu.Lock()
	cb.failures = 0
	cb.openUntil = time.Time{}
	cb.mu.Unlock()
}

func (cb *CircuitBreaker) RecordFailure(ctx context.Context) bool {
	if cb == nil {
		return false
	}
	if cb.redis != nil {
		pipe := cb.redis.Pipeline()
		incr := pipe.Incr(ctx, "assistant:circuit:failures")
		pipe.Expire(ctx, "assistant:circuit:failures", cb.cooldown)
		if _, err := pipe.Exec(ctx); err == nil && int(incr.Val()) >= cb.threshold {
			_ = cb.redis.Set(ctx, "assistant:circuit:open", "1", cb.cooldown).Err()
			return true
		}
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.failures++
	if cb.failures >= cb.threshold {
		cb.openUntil = cb.nowProvider().Add(cb.cooldown)
		return true
	}
	return false
}

// AssistantPolicy governs timeouts, loops, confirmations, quotas, and role permissions.
type AssistantPolicy struct {
	Model              string
	RequestTimeout     time.Duration
	StreamTimeout      time.Duration
	MaxToolLoops       int
	MaxContextMessages int
	MaxResultRows      int
	ConfirmationTTL    time.Duration
	RateLimitPerMinute int64
	RoleDeniedTools    map[string]map[string]bool
	AdminRequiresScope bool
}

func NewPolicy(cfg config.AIConfig) AssistantPolicy {
	reqTimeout := cfg.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = 20 * time.Second
	}
	streamTimeout := cfg.StreamTimeout
	if streamTimeout <= 0 {
		streamTimeout = 60 * time.Second
	}
	maxLoops := cfg.MaxToolLoops
	if maxLoops <= 0 {
		maxLoops = 6
	}
	confirmTTL := cfg.ConfirmationTTL
	if confirmTTL <= 0 {
		confirmTTL = 15 * time.Minute
	}
	rateLimit := cfg.RateLimitPerMinute
	if rateLimit <= 0 {
		rateLimit = 20
	}
	model := strings.TrimSpace(cfg.ActiveModel())
	if model == "" {
		model = "gemini-2.5-flash"
	}

	return AssistantPolicy{
		Model:              model,
		RequestTimeout:     reqTimeout,
		StreamTimeout:      streamTimeout,
		MaxToolLoops:       maxLoops,
		MaxContextMessages: 16,
		MaxResultRows:      15,
		ConfirmationTTL:    confirmTTL,
		RateLimitPerMinute: rateLimit,
		RoleDeniedTools: map[string]map[string]bool{
			// Platform admin without explicit owner/staff role cannot execute tenant business mutations via AI.
			"admin": {
				ToolPrepareInvoice:      true,
				ToolRecordPayment:       true,
				ToolCreateOrder:         true,
				ToolAdjustStock:         true,
				ToolSendPaymentReminder: true,
			},
		},
	}
}

func (p AssistantPolicy) CanExecuteTool(role string, tool ToolDefinition) bool {
	normRole := strings.ToLower(strings.TrimSpace(role))
	if normRole == "" {
		return false
	}
	if denied, ok := p.RoleDeniedTools[normRole]; ok && denied[tool.Name] {
		return false
	}
	for _, allowed := range tool.AllowedRoles {
		if strings.EqualFold(allowed, normRole) {
			return true
		}
	}
	return false
}

// EstimateCostMicros estimates micro-dollars (1e-6 USD) from token counts for telemetry and soft caps.
func EstimateCostMicros(model string, inputTokens, outputTokens int) int64 {
	// Default baseline (~gemini-2.5-flash: $0.30/1M input, $2.50/1M output).
	var inPerMillionMicros int64 = 300_000
	var outPerMillionMicros int64 = 2_500_000

	lower := strings.ToLower(model)
	switch {
	case strings.Contains(lower, "gemini") && strings.Contains(lower, "lite"):
		inPerMillionMicros = 100_000
		outPerMillionMicros = 400_000
	case strings.Contains(lower, "gemini") && strings.Contains(lower, "pro"):
		inPerMillionMicros = 1_250_000
		outPerMillionMicros = 10_000_000
	case strings.Contains(lower, "gemini"):
		inPerMillionMicros = 300_000
		outPerMillionMicros = 2_500_000
	case strings.Contains(lower, "gpt-4.1-nano") || strings.Contains(lower, "gpt-4o-mini"):
		inPerMillionMicros = 150_000
		outPerMillionMicros = 600_000
	case strings.Contains(lower, "gpt-4.1-mini"):
		inPerMillionMicros = 400_000
		outPerMillionMicros = 1_600_000
	case strings.Contains(lower, "gpt-4.1") || strings.Contains(lower, "gpt-4o"):
		inPerMillionMicros = 2_000_000
		outPerMillionMicros = 8_000_000
	}

	inCost := (int64(inputTokens) * inPerMillionMicros) / 1_000_000
	outCost := (int64(outputTokens) * outPerMillionMicros) / 1_000_000
	if inputTokens > 0 && inCost == 0 {
		inCost = 1
	}
	if outputTokens > 0 && outCost == 0 {
		outCost = 1
	}
	return inCost + outCost
}

func CurrentPeriodWindow(now time.Time) (key string, start, end time.Time) {
	utc := now.UTC()
	start = time.Date(utc.Year(), utc.Month(), 1, 0, 0, 0, 0, time.UTC)
	end = start.AddDate(0, 1, 0)
	key = fmt.Sprintf("%04d-%02d", utc.Year(), int(utc.Month()))
	return key, start, end
}

func TruncateForTitle(raw string, maxRunes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "New conversation"
	}
	cleaned := strings.Join(strings.Fields(trimmed), " ")
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func MaskPhone(phone *string) *string {
	if phone == nil {
		return nil
	}
	s := strings.TrimSpace(*phone)
	if s == "" {
		return nil
	}
	if len(s) <= 4 {
		masked := "****"
		return &masked
	}
	masked := strings.Repeat("*", len(s)-4) + s[len(s)-4:]
	return &masked
}

func MaskEmail(email *string) *string {
	if email == nil {
		return nil
	}
	s := strings.TrimSpace(*email)
	if s == "" {
		return nil
	}
	at := strings.IndexByte(s, '@')
	if at <= 1 {
		masked := "***"
		if at > 0 {
			masked += s[at:]
		}
		return &masked
	}
	masked := s[:1] + "***" + s[at:]
	return &masked
}
