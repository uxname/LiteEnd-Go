package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/db/sqlc"
)

// fakeProfiles implements Profiles for the mock-auth path (no real OIDC).
type fakeProfiles struct {
	mockUser sqlc.Profile
	bySub    map[string]sqlc.Profile
}

func (f fakeProfiles) FindOrCreateBySub(_ context.Context, sub string) (sqlc.Profile, error) {
	return sqlc.Profile{OidcSub: sub}, nil
}

func (f fakeProfiles) FindBySub(_ context.Context, sub string) (*sqlc.Profile, error) {
	if p, ok := f.bySub[sub]; ok {
		return &p, nil
	}
	// Any non-nil error signals "not found" to AuthenticateCreds.
	return nil, context.Canceled
}

func (f fakeProfiles) FindOrCreateMockUser(context.Context) (sqlc.Profile, error) {
	return f.mockUser, nil
}

func newMockMiddleware(p Profiles) *Middleware {
	return NewMiddleware(nil, p, true)
}

func TestAuthenticateCreds_MockDefaultUser(t *testing.T) {
	t.Parallel()
	m := newMockMiddleware(fakeProfiles{mockUser: sqlc.Profile{ID: 42, OidcSub: "mock-oidc-sub"}})
	user, _, _ := m.AuthenticateCreds(context.Background(), "", "")
	require.NotNil(t, user)
	require.Equal(t, int32(42), user.ID)
}

func TestAuthenticateCreds_MockSubImpersonation(t *testing.T) {
	t.Parallel()
	m := newMockMiddleware(fakeProfiles{
		mockUser: sqlc.Profile{ID: 42},
		bySub:    map[string]sqlc.Profile{"alice": {ID: 7, OidcSub: "alice"}},
	})
	user, _, _ := m.AuthenticateCreds(context.Background(), "", "alice")
	require.NotNil(t, user)
	require.Equal(t, int32(7), user.ID, "x-mock-sub should impersonate the matching profile")
}

func TestAuthenticateCreds_NoMockNoBearerIsNil(t *testing.T) {
	t.Parallel()
	m := NewMiddleware(nil, fakeProfiles{}, false)
	user, _, _ := m.AuthenticateCreds(context.Background(), "", "")
	require.Nil(t, user)
}

// failingMockProfiles makes the mock-identity lookup fail, which must degrade to
// an anonymous request rather than a panic or a fabricated user.
type failingMockProfiles struct{ fakeProfiles }

func (failingMockProfiles) FindOrCreateMockUser(context.Context) (sqlc.Profile, error) {
	return sqlc.Profile{}, errors.New("db down")
}

func TestAuthenticateCreds_MockUserLookupFailureIsAnonymous(t *testing.T) {
	t.Parallel()
	m := newMockMiddleware(failingMockProfiles{})
	user, _, _ := m.AuthenticateCreds(context.Background(), "", "")
	require.Nil(t, user)
}

// --- RequireAuth (REST guard, e.g. POST /upload) ---

func TestRequireAuth_RejectsAnonymousWith401(t *testing.T) {
	t.Parallel()
	m := NewMiddleware(nil, fakeProfiles{}, false)
	h := m.RequireAuth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("the guarded handler must not run for an anonymous request")
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/upload", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestRequireAuth_PassesAuthenticatedUserDownstream(t *testing.T) {
	t.Parallel()
	m := newMockMiddleware(fakeProfiles{mockUser: sqlc.Profile{ID: 42, OidcSub: "mock-oidc-sub"}})
	var seen *sqlc.Profile
	h := m.RequireAuth(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen, _ = UserFromContext(r.Context())
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/upload", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, seen, "the guarded handler must see the user in its context")
	require.Equal(t, int32(42), seen.ID)
}

func blockedProfile() sqlc.Profile {
	return sqlc.Profile{ID: 7, OidcSub: "bad", BlockedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}}
}

// A blocked person is refused as blocked, never as anonymous and never swapped
// for another identity.
func TestBlockedUser_IsRefusedOnEveryPath(t *testing.T) {
	t.Parallel()
	m := newMockMiddleware(fakeProfiles{
		mockUser: sqlc.Profile{ID: 42},
		bySub:    map[string]sqlc.Profile{"bad": blockedProfile()},
	})

	user, _, err := m.AuthenticateCreds(context.Background(), "", "bad")
	require.ErrorIs(t, err, ErrBlocked)
	require.Nil(t, user)

	request := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("x-mock-sub", "bad")
		return r
	}

	rec := httptest.NewRecorder()
	m.RequireAuth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a blocked user reached the handler")
	})).ServeHTTP(rec, request())
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "Account is blocked")

	var guard error
	m.Optional(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, guard = Require(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), request())
	require.ErrorIs(t, guard, ErrBlocked)
}
