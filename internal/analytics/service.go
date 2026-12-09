package analytics

import (
	"context"
	"fmt"
	"time"
)

type Store interface {
	GetBusinessConfig(ctx context.Context, businessID string) (BusinessConfig, error)
	GetDashboardSummary(ctx context.Context, businessID string, cfg BusinessConfig, period Period, loc *time.Location, now time.Time) (*DashboardSummary, error)
	GetSalesAnalytics(ctx context.Context, businessID string, cfg BusinessConfig, granularity Granularity, period Period, now time.Time) (*SalesAnalytics, error)
	GetInventoryAnalytics(ctx context.Context, businessID string, cfg BusinessConfig, period Period, limit int) (*InventoryAnalytics, error)
	GetCustomerAnalytics(ctx context.Context, businessID string, cfg BusinessConfig, period Period, loc *time.Location, now time.Time, limit int) (*CustomerAnalytics, error)
}

type Service struct {
	repo  Store
	cache Cache
	nowFn func() time.Time
}

func NewService(repo Store, cache Cache) *Service {
	return &Service{
		repo:  repo,
		cache: cache,
		nowFn: func() time.Time { return time.Now().UTC() },
	}
}

func (s *Service) resolveContext(ctx context.Context, businessID, rawFrom, rawTo string) (BusinessConfig, Period, *time.Location, time.Time, error) {
	cfg, err := s.repo.GetBusinessConfig(ctx, businessID)
	if err != nil {
		return BusinessConfig{}, Period{}, nil, time.Time{}, err
	}
	loc, locErr := time.LoadLocation(cfg.Timezone)
	if locErr != nil {
		loc = time.UTC
		cfg.Timezone = "UTC"
	}

	var fromOpt, toOpt *time.Time
	if rawFrom != "" {
		parsed, err := ParseDateBound(rawFrom, loc, false)
		if err != nil {
			return BusinessConfig{}, Period{}, nil, time.Time{}, err
		}
		fromOpt = &parsed
	}
	if rawTo != "" {
		parsed, err := ParseDateBound(rawTo, loc, true)
		if err != nil {
			return BusinessConfig{}, Period{}, nil, time.Time{}, err
		}
		toOpt = &parsed
	}

	now := s.nowFn().UTC()
	period, err := ResolvePeriod(fromOpt, toOpt, now, loc)
	if err != nil {
		return BusinessConfig{}, Period{}, nil, time.Time{}, err
	}
	return cfg, period, loc, now, nil
}

func (s *Service) GetDashboardSummary(ctx context.Context, businessID, rawFrom, rawTo string) (*DashboardSummary, error) {
	cfg, period, loc, now, err := s.resolveContext(ctx, businessID, rawFrom, rawTo)
	if err != nil {
		return nil, err
	}

	scope := fmt.Sprintf("summary:%s:%s", period.From.Format(time.RFC3339), period.To.Format(time.RFC3339))
	if s.cache != nil {
		var cached DashboardSummary
		if s.cache.Get(ctx, businessID, scope, &cached) {
			return &cached, nil
		}
	}

	res, err := s.repo.GetDashboardSummary(ctx, businessID, cfg, period, loc, now)
	if err != nil {
		return nil, err
	}
	if s.cache != nil {
		s.cache.Set(ctx, businessID, scope, res)
	}
	return res, nil
}

func (s *Service) GetSalesAnalytics(ctx context.Context, businessID string, granularity Granularity, rawFrom, rawTo string) (*SalesAnalytics, error) {
	if granularity == "" {
		granularity = GranularityDay
	}
	if !IsValidGranularity(granularity) {
		return nil, ErrInvalidQueryParameter
	}

	cfg, period, _, now, err := s.resolveContext(ctx, businessID, rawFrom, rawTo)
	if err != nil {
		return nil, err
	}

	scope := fmt.Sprintf("sales:%s:%s:%s", granularity, period.From.Format(time.RFC3339), period.To.Format(time.RFC3339))
	if s.cache != nil {
		var cached SalesAnalytics
		if s.cache.Get(ctx, businessID, scope, &cached) {
			return &cached, nil
		}
	}

	res, err := s.repo.GetSalesAnalytics(ctx, businessID, cfg, granularity, period, now)
	if err != nil {
		return nil, err
	}
	if s.cache != nil {
		s.cache.Set(ctx, businessID, scope, res)
	}
	return res, nil
}

func (s *Service) GetInventoryAnalytics(ctx context.Context, businessID, rawFrom, rawTo string, limit int) (*InventoryAnalytics, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}

	cfg, period, _, _, err := s.resolveContext(ctx, businessID, rawFrom, rawTo)
	if err != nil {
		return nil, err
	}

	scope := fmt.Sprintf("inventory:%d:%s:%s", limit, period.From.Format(time.RFC3339), period.To.Format(time.RFC3339))
	if s.cache != nil {
		var cached InventoryAnalytics
		if s.cache.Get(ctx, businessID, scope, &cached) {
			return &cached, nil
		}
	}

	res, err := s.repo.GetInventoryAnalytics(ctx, businessID, cfg, period, limit)
	if err != nil {
		return nil, err
	}
	if s.cache != nil {
		s.cache.Set(ctx, businessID, scope, res)
	}
	return res, nil
}

func (s *Service) GetCustomerAnalytics(ctx context.Context, businessID, rawFrom, rawTo string, limit int) (*CustomerAnalytics, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}

	cfg, period, loc, now, err := s.resolveContext(ctx, businessID, rawFrom, rawTo)
	if err != nil {
		return nil, err
	}

	scope := fmt.Sprintf("customers:%d:%s:%s", limit, period.From.Format(time.RFC3339), period.To.Format(time.RFC3339))
	if s.cache != nil {
		var cached CustomerAnalytics
		if s.cache.Get(ctx, businessID, scope, &cached) {
			return &cached, nil
		}
	}

	res, err := s.repo.GetCustomerAnalytics(ctx, businessID, cfg, period, loc, now, limit)
	if err != nil {
		return nil, err
	}
	if s.cache != nil {
		s.cache.Set(ctx, businessID, scope, res)
	}
	return res, nil
}
