// Package auth handles OIDC/JWT verification, the authenticated-user context,
// HTTP middleware, and the permissions the GraphQL gate and handlers check.
package auth

import (
	"context"
	"errors"

	"github.com/uxname/liteend-go/internal/db/sqlc"
)

// ErrUnauthenticated is returned when no authenticated user is present.
var ErrUnauthenticated = errors.New("unauthenticated")

// ErrForbidden is returned when the user lacks a required permission.
var ErrForbidden = errors.New("forbidden")

// ErrUnavailable is returned when the caller sent credentials that could not be
// checked (OIDC provider or database down): retry, do not sign in again.
var ErrUnavailable = errors.New("authentication temporarily unavailable")

// ErrBlocked is returned for valid credentials of a person the operator blocked.
var ErrBlocked = errors.New("account blocked")

type ctxKey struct{}

// refusalKey carries why a request's credentials got no user (ErrUnavailable or
// ErrBlocked).
type refusalKey struct{}

var userKey ctxKey //nolint:gochecknoglobals // unique context-key sentinel (idiomatic Go)

// WithUser returns a copy of ctx carrying the authenticated profile.
func WithUser(ctx context.Context, p *sqlc.Profile) context.Context {
	return context.WithValue(ctx, userKey, p)
}

// UserFromContext returns the authenticated profile, if any.
func UserFromContext(ctx context.Context) (*sqlc.Profile, bool) {
	p, ok := ctx.Value(userKey).(*sqlc.Profile)
	return p, ok && p != nil
}

// Require returns the authenticated profile or ErrUnauthenticated.
func Require(ctx context.Context) (*sqlc.Profile, error) {
	if p, ok := UserFromContext(ctx); ok {
		return p, nil
	}
	if err, ok := ctx.Value(refusalKey{}).(error); ok {
		return nil, err
	}
	return nil, ErrUnauthenticated
}
