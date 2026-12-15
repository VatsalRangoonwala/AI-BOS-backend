package httpserver

import (
	"crypto/subtle"
	"net/http"
	"strings"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/authctx"
	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/platform/security"
)

const (
	AccessCookieName  = "aibos_access_token"
	RefreshCookieName = "aibos_refresh_token"
	CSRFCookieName    = "aibos_csrf_token"
	CSRFHeaderName    = "X-CSRF-Token"
)

// Authenticate extracts and verifies JWT access tokens from Authorization header or cookie.
func Authenticate(jwtSecret []byte) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenString, source := extractToken(r)
			if tokenString != "" {
				claims, err := security.ValidateAccessToken(tokenString, jwtSecret)
				if err == nil && claims != nil {
					ctx := authctx.WithAuth(r.Context(), authctx.AuthUser{
						ID:    claims.UserID,
						Email: claims.Email,
					})
					ctx = authctx.WithAuthSource(ctx, source)
					r = r.WithContext(ctx)
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RequireAuth enforces that the request has an authenticated user.
func RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, ok := authctx.UserFromContext(r.Context())
		if !ok {
			writeError(w, r, http.StatusUnauthorized, "unauthorized", "Authentication is required", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireTenantRole enforces that the active membership has one of the allowed roles.
func RequireTenantRole(allowedRoles ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenant, ok := authctx.TenantFromContext(r.Context())
			if !ok {
				writeError(w, r, http.StatusForbidden, "forbidden", "No tenant context", nil)
				return
			}

			allowed := false
			for _, role := range allowedRoles {
				if tenant.Role == role {
					allowed = true
					break
				}
			}

			if !allowed {
				writeError(w, r, http.StatusForbidden, "forbidden", "Insufficient role permissions for this operation", nil)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// RequireCSRFForCookies enforces double-submit CSRF validation on cookie-authenticated mutations.
func RequireCSRFForCookies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}

		source, ok := authctx.AuthSourceFromContext(r.Context())
		if ok && source == authctx.AuthSourceCookie && !ValidateCSRF(r) {
			writeError(w, r, http.StatusForbidden, "csrf_invalid", "Missing or invalid CSRF token", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ValidateCSRF checks that the X-CSRF-Token header matches the aibos_csrf_token double-submit cookie.
func ValidateCSRF(r *http.Request) bool {
	cookie, err := r.Cookie(CSRFCookieName)
	if err != nil {
		return false
	}
	cookieVal := strings.TrimSpace(cookie.Value)
	headerVal := strings.TrimSpace(r.Header.Get(CSRFHeaderName))
	if len(cookieVal) < 16 || len(cookieVal) != len(headerVal) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cookieVal), []byte(headerVal)) == 1
}

func extractToken(r *http.Request) (string, authctx.AuthSource) {
	authHeader := r.Header.Get("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer ")), authctx.AuthSourceBearer
	}

	if cookie, err := r.Cookie(AccessCookieName); err == nil && cookie.Value != "" {
		return cookie.Value, authctx.AuthSourceCookie
	}

	return "", ""
}
