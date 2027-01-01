package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/httperr"
	"github.com/uxname/liteend-go/internal/logger"
)

// userContext attaches the authenticated user to ctx and enriches the
// request-scoped logger with user_id, so every downstream log line is
// attributable to the user (alongside the request_id added by middleware).
func userContext(ctx context.Context, user *sqlc.Profile) context.Context {
	ctx = WithUser(ctx, user)
	return logger.Into(ctx, logger.From(ctx).With(slog.Int("user_id", int(user.ID))))
}

// Profiles is the profile operations the auth layer depends on.
type Profiles interface {
	FindOrCreateBySub(ctx context.Context, sub string) (sqlc.Profile, error)
	FindBySub(ctx context.Context, sub string) (*sqlc.Profile, error)
	FindOrCreateMockUser(ctx context.Context) (sqlc.Profile, error)
}

// Middleware authenticates requests and injects the user into the context.
type Middleware struct {
	verifier    *Verifier
	profiles    Profiles
	mockEnabled bool
}

// NewMiddleware builds the auth middleware. mockEnabled mirrors
// OIDC_MOCK_ENABLED && env != production. There is no injected logger on
// purpose: every line this middleware writes is request-scoped, so it logs via
// logger.From(ctx) and inherits the request_id (and the caller's identity once
// resolved) — a security event nobody can tie to a request or an IP is close to
// useless.
func NewMiddleware(v *Verifier, p Profiles, mockEnabled bool) *Middleware {
	return &Middleware{verifier: v, profiles: p, mockEnabled: mockEnabled}
}

// Optional attaches the authenticated user to the context when a valid token
// (or mock identity) is present, but never rejects the request. Enforcement is
// left to the GraphQL gate, resolvers and route guards (Require / RequirePermission / RequireAuth).
func (m *Middleware) Optional(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Optional never rejects (enforcement is left to resolver guards), but the
		// guards must tell an outage or a block from a missing login.
		user, _, err := m.resolve(r.Context(), bearerToken(r), r.Header.Get("x-mock-sub"))
		switch {
		case err != nil:
			r = r.WithContext(context.WithValue(r.Context(), refusalKey{}, err))
		case user != nil:
			r = r.WithContext(userContext(r.Context(), user))
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAuth rejects requests without an authenticated user (used for REST,
// e.g. POST /upload).
func (m *Middleware) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _, err := m.resolve(r.Context(), bearerToken(r), r.Header.Get("x-mock-sub"))
		if errors.Is(err, ErrBlocked) {
			httperr.Write(w, http.StatusForbidden, "Account is blocked")
			return
		}
		if err != nil {
			// The token may well be valid — the OIDC provider or the database we need
			// to check it is down. 503 (not 401) tells the client to retry rather
			// than re-authenticate.
			httperr.Write(w, http.StatusServiceUnavailable, "Authentication temporarily unavailable")
			return
		}
		if user == nil {
			httperr.Write(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(userContext(r.Context(), user)))
	})
}

// AuthenticateCreds resolves a user from raw credentials; the error is
// ErrUnauthenticated, ErrBlocked, or ErrUnavailable when they could not be checked. Shared by
// the HTTP middleware (headers) and the WebSocket init func (connection payload),
// so subscriptions authenticate exactly like queries/mutations. expiresAt is the
// bearer token's expiry (zero for a mock identity), so a WebSocket can end with
// its token.
func (m *Middleware) AuthenticateCreds(ctx context.Context, bearer, mockSub string) (user *sqlc.Profile, expiresAt time.Time, err error) {
	user, expiresAt, err = m.resolve(ctx, bearer, mockSub)
	if err == nil && user == nil {
		err = ErrUnauthenticated
	}
	return user, expiresAt, err
}

// resolve is the one place credentials become a user, so a block holds on every
// authenticated path. No user and no error is an anonymous caller.
func (m *Middleware) resolve(ctx context.Context, bearer, mockSub string) (*sqlc.Profile, time.Time, error) {
	user, expiresAt, unavailable := m.identify(ctx, bearer, mockSub)
	switch {
	case unavailable:
		return nil, time.Time{}, ErrUnavailable
	case user != nil && user.BlockedAt.Valid:
		logger.From(ctx).Warn("blocked user refused", "user_id", user.ID)
		return nil, time.Time{}, ErrBlocked
	}
	return user, expiresAt, nil
}

// identify authenticates raw credentials and reports whether failure was due to
// the OIDC provider or the database being down (vs. a missing/invalid token), so
// callers can return 503 instead of a misleading 401.
func (m *Middleware) identify(
	ctx context.Context, bearer, mockSub string,
) (user *sqlc.Profile, expiresAt time.Time, unavailable bool) {
	if m.mockEnabled {
		if mockSub != "" {
			if p, err := m.profiles.FindBySub(ctx, mockSub); err == nil && p != nil {
				return p, time.Time{}, false
			}
		}
		p, err := m.profiles.FindOrCreateMockUser(ctx)
		if err != nil {
			logger.From(ctx).Error("mock user resolution failed", "error", err)
			return nil, time.Time{}, true
		}
		return &p, time.Time{}, false
	}

	if bearer == "" {
		return nil, time.Time{}, false
	}
	sub, expiresAt, err := m.verifier.Verify(ctx, bearer)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			logger.From(ctx).Warn("oidc provider unavailable during token verification", "error", err)
			return nil, time.Time{}, true
		}
		// A failed verification is a security-relevant event; log at Warn so it is
		// visible at production log levels (not just Debug).
		logger.From(ctx).Warn("token verification failed", "error", err)
		return nil, time.Time{}, false
	}
	p, err := m.profiles.FindOrCreateBySub(ctx, sub)
	if err != nil {
		logger.From(ctx).Error("find-or-create profile failed", "error", err)
		return nil, time.Time{}, true
	}
	return &p, expiresAt, false
}

// parseBearer splits an "Authorization: Bearer ..." value into its token.
// ok is false when the value carries no (case-insensitive) "Bearer " prefix.
func parseBearer(authHeader string) (token string, ok bool) {
	const prefix = "Bearer "
	if len(authHeader) > len(prefix) && strings.EqualFold(authHeader[:len(prefix)], prefix) {
		return authHeader[len(prefix):], true
	}
	return "", false
}

// StripBearer extracts the token from an "Authorization: Bearer ..." value,
// returning the input unchanged when it has no Bearer prefix (the WebSocket
// init payload may already carry the raw token).
func StripBearer(authHeader string) string {
	if token, ok := parseBearer(authHeader); ok {
		return token
	}
	return authHeader
}

// bearerToken returns the request's bearer token, or "" when the Authorization
// header is missing or lacks the Bearer prefix.
func bearerToken(r *http.Request) string {
	token, _ := parseBearer(r.Header.Get("Authorization"))
	return token
}
