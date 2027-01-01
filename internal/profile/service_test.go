package profile

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/logger"
	"github.com/uxname/liteend-go/internal/redis"
)

// fakeQuerier is an in-memory Querier.
type fakeQuerier struct {
	mu      sync.Mutex
	bySub   map[string]sqlc.Profile
	nextID  int32
	creates int
	updates int

	accessWrites int
}

func newFakeQuerier() *fakeQuerier {
	return &fakeQuerier{bySub: map[string]sqlc.Profile{}, nextID: 1}
}

func (f *fakeQuerier) GetProfileByOIDCSub(_ context.Context, sub string) (sqlc.Profile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.bySub[sub]
	if !ok {
		return sqlc.Profile{}, pgx.ErrNoRows
	}
	return p, nil
}

func (f *fakeQuerier) CreateProfile(_ context.Context, sub string) (sqlc.Profile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	p := sqlc.Profile{ID: f.nextID, OidcSub: sub, Roles: []sqlc.ProfileRole{sqlc.ProfileRoleUSER}}
	f.nextID++
	f.bySub[sub] = p
	return p, nil
}

func (f *fakeQuerier) UpdateProfile(_ context.Context, arg sqlc.UpdateProfileParams) (sqlc.UpdateProfileRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates++
	for sub, p := range f.bySub {
		if p.ID == arg.ID {
			previous := p.AvatarUrl
			if arg.DisplayName != nil {
				p.DisplayName = arg.DisplayName
			}
			if arg.Bio != nil {
				p.Bio = arg.Bio
			}
			if arg.AvatarUrl != nil {
				p.AvatarUrl = arg.AvatarUrl
			}
			f.bySub[sub] = p
			return sqlc.UpdateProfileRow{Profile: p, PreviousAvatarUrl: previous}, nil
		}
	}
	return sqlc.UpdateProfileRow{}, pgx.ErrNoRows
}

func (f *fakeQuerier) SetProfileAccess(_ context.Context, arg sqlc.SetProfileAccessParams) (sqlc.Profile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accessWrites++
	for sub, p := range f.bySub {
		if p.ID == arg.ID {
			p.Roles = arg.Roles
			f.bySub[sub] = p
			return p, nil
		}
	}
	return sqlc.Profile{}, pgx.ErrNoRows
}

func (f *fakeQuerier) CountProfiles(_ context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.bySub)), nil
}

// fakeCache is an in-memory Cache.
type fakeCache struct {
	mu     sync.Mutex
	data   map[string]string
	hits   int
	getErr error // when set, every read fails with it (Redis is down)
}

func newFakeCache() *fakeCache { return &fakeCache{data: map[string]string{}} }

func (c *fakeCache) GetString(_ context.Context, key string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.getErr != nil {
		return "", c.getErr
	}
	v, ok := c.data[key]
	if !ok {
		return "", redis.ErrCacheMiss
	}
	c.hits++
	return v, nil
}

func (c *fakeCache) SetString(_ context.Context, key, value string, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = value
	return nil
}

func (c *fakeCache) AddString(ctx context.Context, key, value string, ttl time.Duration) error {
	c.mu.Lock()
	_, held := c.data[key]
	c.mu.Unlock()
	if held {
		return nil
	}
	return c.SetString(ctx, key, value, ttl)
}

func (c *fakeCache) Delete(_ context.Context, keys ...string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		delete(c.data, k)
	}
	return nil
}

func newService() (*Service, *fakeQuerier, *fakeCache) {
	q := newFakeQuerier()
	c := newFakeCache()
	return New(q, c), q, c
}

func TestFindOrCreateBySub_CreatesThenCaches(t *testing.T) {
	t.Parallel()
	svc, q, c := newService()
	ctx := context.Background()

	p, err := svc.FindOrCreateBySub(ctx, "sub-1")
	require.NoError(t, err)
	require.Equal(t, int32(1), p.ID)
	require.Equal(t, 1, q.creates)
	require.Equal(t, []sqlc.ProfileRole{sqlc.ProfileRoleUSER}, p.Roles)

	// Second call must hit the cache (no new create, no DB read).
	_, err = svc.FindOrCreateBySub(ctx, "sub-1")
	require.NoError(t, err)
	require.Equal(t, 1, q.creates, "should not create again")
	require.Positive(t, c.hits, "second call should hit cache")
}

// A cache that is down must not look like a cache that is empty: the request is
// still served from the database, but the failure leaves exactly one WARN line.
// An ordinary miss leaves none.
func TestFindOrCreateBySub_CacheReadFailureIsLogged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		getErr   error
		wantLogs int
	}{
		{"miss is silent", nil, 0},
		{"failure is logged", errors.New("dial tcp: connection refused"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, _, c := newService()
			c.getErr = tc.getErr
			var buf bytes.Buffer
			ctx := logger.Into(context.Background(), slog.New(slog.NewJSONHandler(&buf, nil)))

			p, err := svc.FindOrCreateBySub(ctx, "sub-down")
			require.NoError(t, err, "a cache failure must fall through to the database")
			require.Equal(t, "sub-down", p.OidcSub)

			require.Equal(t, tc.wantLogs, strings.Count(buf.String(), `"msg":"profile cache read failed"`))
			if tc.wantLogs > 0 {
				require.Contains(t, buf.String(), `"level":"WARN"`)
				require.Contains(t, buf.String(), "connection refused")
			}
		})
	}
}

func TestFindOrCreateBySub_ExistingNoCreate(t *testing.T) {
	t.Parallel()
	svc, q, _ := newService()
	ctx := context.Background()
	_, _ = q.CreateProfile(ctx, "sub-2")

	p, err := svc.FindOrCreateBySub(ctx, "sub-2")
	require.NoError(t, err)
	require.Equal(t, "sub-2", p.OidcSub)
	require.Equal(t, 1, q.creates)
}

func TestUpdate_InvalidatesCache(t *testing.T) {
	t.Parallel()
	svc, _, c := newService()
	ctx := context.Background()
	created, err := svc.FindOrCreateBySub(ctx, "sub-3")
	require.NoError(t, err)

	name := "Bob"
	updated, _, err := svc.Update(ctx, created.ID, "sub-3", UpdateParams{DisplayName: &name})
	require.NoError(t, err)
	require.NotNil(t, updated.DisplayName)
	require.Equal(t, "Bob", *updated.DisplayName)

	// The next read must see the new value, not the cached old one.
	got, err := svc.FindBySub(ctx, "sub-3")
	require.NoError(t, err)
	require.NotNil(t, got.DisplayName)
	require.Equal(t, "Bob", *got.DisplayName)
	require.Empty(t, c.data[config.ProfileCacheKeyPrefix+"sub-3"], "held empty after a write")
}

func TestFindOrCreateMockUser_HasAdminRole(t *testing.T) {
	t.Parallel()
	svc, _, _ := newService()
	p, err := svc.FindOrCreateMockUser(context.Background())
	require.NoError(t, err)
	require.Equal(t, MockSub, p.OidcSub)
	require.Contains(t, p.Roles, sqlc.ProfileRoleADMIN)
	require.Contains(t, p.Roles, sqlc.ProfileRoleUSER)
	require.Nil(t, p.AvatarUrl) // nothing is forced: upload and removal work as for a real user
}

// What an administrator list reads is the row, so the mock user's roles must be in it.
func TestFindOrCreateMockUser_StoresTheRoles(t *testing.T) {
	t.Parallel()
	svc, q, c := newService()
	ctx := context.Background()
	p, err := svc.FindOrCreateMockUser(ctx)
	require.NoError(t, err)

	stored, err := q.GetProfileByOIDCSub(ctx, MockSub)
	require.NoError(t, err)
	require.Equal(t, p.Roles, stored.Roles)
	require.Contains(t, stored.Roles, sqlc.ProfileRoleADMIN)
	require.Empty(t, c.data[config.ProfileCacheKeyPrefix+MockSub], "a cached copy with the old roles is dropped")

	_, err = svc.FindOrCreateMockUser(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, q.accessWrites, "roles already stored are not written again")
}

func TestCount(t *testing.T) {
	t.Parallel()
	svc, _, _ := newService()
	ctx := context.Background()
	_, _ = svc.FindOrCreateBySub(ctx, "a")
	_, _ = svc.FindOrCreateBySub(ctx, "b")
	n, err := svc.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
}

// racingQuerier runs hook between the database read and its return.
type racingQuerier struct {
	*fakeQuerier
	hook func()
}

func (q *racingQuerier) GetProfileByOIDCSub(ctx context.Context, sub string) (sqlc.Profile, error) {
	p, err := q.fakeQuerier.GetProfileByOIDCSub(ctx, sub)
	if hook := q.hook; hook != nil {
		q.hook = nil
		hook()
	}
	return p, err
}

func TestFindOrCreateBySub_SlowReadDoesNotOverwriteAnUpdate(t *testing.T) {
	t.Parallel()
	q := &racingQuerier{fakeQuerier: newFakeQuerier()}
	svc := New(q, newFakeCache())
	created, err := q.CreateProfile(t.Context(), "u")
	require.NoError(t, err)
	name := "new"
	q.hook = func() {
		_, _, err := svc.Update(t.Context(), created.ID, "u", UpdateParams{DisplayName: &name})
		require.NoError(t, err)
	}

	_, err = svc.FindOrCreateBySub(t.Context(), "u")
	require.NoError(t, err)
	got, err := svc.FindOrCreateBySub(t.Context(), "u")
	require.NoError(t, err)

	require.Equal(t, &name, got.DisplayName)
}
