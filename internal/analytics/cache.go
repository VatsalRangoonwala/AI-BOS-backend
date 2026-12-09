package analytics

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

type Cache interface {
	Get(ctx context.Context, businessID, scope string, dst any) bool
	Set(ctx context.Context, businessID, scope string, value any)
	InvalidateBusiness(ctx context.Context, businessID string)
}

type RedisCache struct {
	client *redis.Client
	ttl    time.Duration
}

func NewRedisCache(client *redis.Client, ttl time.Duration) *RedisCache {
	if client == nil || ttl <= 0 {
		return nil
	}
	return &RedisCache{client: client, ttl: ttl}
}

func (c *RedisCache) versionKey(businessID string) string {
	return "analytics:v:" + businessID
}

func (c *RedisCache) currentVersion(ctx context.Context, businessID string) int64 {
	if c == nil || c.client == nil {
		return 0
	}
	val, err := c.client.Get(ctx, c.versionKey(businessID)).Result()
	if err != nil {
		return 0
	}
	ver, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return 0
	}
	return ver
}

func (c *RedisCache) dataKey(businessID string, version int64, scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return fmt.Sprintf("analytics:data:%s:v%d:%s", businessID, version, hex.EncodeToString(sum[:12]))
}

func (c *RedisCache) Get(ctx context.Context, businessID, scope string, dst any) bool {
	if c == nil || c.client == nil || c.ttl <= 0 {
		return false
	}
	ver := c.currentVersion(ctx, businessID)
	raw, err := c.client.Get(ctx, c.dataKey(businessID, ver, scope)).Bytes()
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, dst) == nil
}

func (c *RedisCache) Set(ctx context.Context, businessID, scope string, value any) {
	if c == nil || c.client == nil || c.ttl <= 0 {
		return
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return
	}
	ver := c.currentVersion(ctx, businessID)
	_ = c.client.Set(ctx, c.dataKey(businessID, ver, scope), encoded, c.ttl).Err()
}

func (c *RedisCache) InvalidateBusiness(ctx context.Context, businessID string) {
	if c == nil || c.client == nil || businessID == "" {
		return
	}
	pipe := c.client.TxPipeline()
	pipe.Incr(ctx, c.versionKey(businessID))
	pipe.Expire(ctx, c.versionKey(businessID), 24*time.Hour)
	_, _ = pipe.Exec(ctx)
}
