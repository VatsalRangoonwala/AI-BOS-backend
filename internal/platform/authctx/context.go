package authctx

import (
	"context"
	"errors"
)

type contextKey string

type AuthSource string

const (
	AuthSourceBearer AuthSource = "bearer"
	AuthSourceCookie AuthSource = "cookie"
)

const (
	userContextKey       contextKey = "aibos_auth_user"
	authSourceContextKey contextKey = "aibos_auth_source"
	tenantContextKey     contextKey = "aibos_auth_tenant"
)

var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrNoTenantContext = errors.New("no active tenant context")
	ErrUnauthorized    = errors.New("unauthorized: insufficient role permissions")
)

type AuthUser struct {
	ID    string
	Email string
}

type TenantContext struct {
	BusinessID string
	Role       string // "owner", "staff", "admin"
}

// WithAuth stores the authenticated user in the context.
func WithAuth(ctx context.Context, user AuthUser) context.Context {
	return context.WithValue(ctx, userContextKey, user)
}

// UserFromContext retrieves the authenticated user from the context.
func UserFromContext(ctx context.Context) (AuthUser, bool) {
	u, ok := ctx.Value(userContextKey).(AuthUser)
	return u, ok
}

// WithAuthSource records whether the request authenticated via Bearer header or cookie.
func WithAuthSource(ctx context.Context, source AuthSource) context.Context {
	return context.WithValue(ctx, authSourceContextKey, source)
}

// AuthSourceFromContext retrieves the authentication transport source from context.
func AuthSourceFromContext(ctx context.Context) (AuthSource, bool) {
	s, ok := ctx.Value(authSourceContextKey).(AuthSource)
	return s, ok
}

// WithTenant stores the active business/tenant context and membership role.
func WithTenant(ctx context.Context, tenant TenantContext) context.Context {
	return context.WithValue(ctx, tenantContextKey, tenant)
}

// TenantFromContext retrieves the active tenant context.
func TenantFromContext(ctx context.Context) (TenantContext, bool) {
	t, ok := ctx.Value(tenantContextKey).(TenantContext)
	return t, ok
}
