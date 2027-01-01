package profile

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
)

// fakeAccess is one profile, id 2, plus a number of other managers.
type fakeAccess struct {
	target    sqlc.Profile
	others    int64
	locked    bool
	written   *sqlc.SetProfileAccessParams
	commitErr error
}

func (f *fakeAccess) LockAccessChanges(context.Context) error { f.locked = true; return nil }

func (f *fakeAccess) GetProfileForUpdate(_ context.Context, id int32) (sqlc.Profile, error) {
	if id != f.target.ID {
		return sqlc.Profile{}, pgx.ErrNoRows
	}
	return f.target, nil
}

func (f *fakeAccess) CountOtherManagers(_ context.Context, arg sqlc.CountOtherManagersParams) (int64, error) {
	if !f.locked || len(arg.Roles) == 0 {
		return 0, errors.New("counted without the lock or without roles")
	}
	return f.others, nil
}

func (f *fakeAccess) SetProfileAccess(_ context.Context, arg sqlc.SetProfileAccessParams) (sqlc.Profile, error) {
	f.written = &arg
	return sqlc.Profile{ID: arg.ID, OidcSub: f.target.OidcSub, Roles: arg.Roles}, nil
}

func (f *fakeAccess) tx(ctx context.Context, fn func(context.Context, AccessTx) error) error {
	if err := fn(ctx, f); err != nil {
		return err
	}
	return f.commitErr
}

var (
	userOnly  = []sqlc.ProfileRole{sqlc.ProfileRoleUSER}
	withAdmin = []sqlc.ProfileRole{sqlc.ProfileRoleADMIN, sqlc.ProfileRoleUSER}
)

func newAccess(roles []sqlc.ProfileRole, blocked bool, others int64) (*Admin, *fakeAccess, *fakeCache) {
	f := &fakeAccess{
		target: sqlc.Profile{ID: 2, OidcSub: "t", Roles: roles, BlockedAt: pgtype.Timestamptz{Valid: blocked}},
		others: others,
	}
	svc, _, cache := newService()
	cache.data[config.ProfileCacheKeyPrefix+"t"] = "the old copy"
	return NewAdmin(nil, f.tx, svc), f, cache
}

func TestAdmin_TheLastManagerStays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, actor := range []int32{1, 2} { // someone else, or the manager themself
		a, f, _ := newAccess(withAdmin, false, 0)
		_, err := a.SetRoles(ctx, actor, 2, userOnly)
		require.ErrorIs(t, err, ErrLastManager)
		require.Nil(t, f.written)
	}
	a, f, _ := newAccess(withAdmin, false, 0)
	_, err := a.SetBlocked(ctx, 1, 2, true)
	require.ErrorIs(t, err, ErrLastManager)
	require.Nil(t, f.written)
}

func TestAdmin_ChangesThatKeepAManager(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, run := range map[string]func() error{
		"demote one of two": func() error {
			a, _, _ := newAccess(withAdmin, false, 1)
			_, err := a.SetRoles(ctx, 1, 2, userOnly)
			return err
		},
		"block one of two": func() error {
			a, _, _ := newAccess(withAdmin, false, 1)
			_, err := a.SetBlocked(ctx, 1, 2, true)
			return err
		},
		"the only manager keeps the role": func() error {
			a, _, _ := newAccess(withAdmin, false, 0)
			_, err := a.SetRoles(ctx, 2, 2, withAdmin)
			return err
		},
		"block a user": func() error {
			a, _, _ := newAccess(userOnly, false, 0)
			_, err := a.SetBlocked(ctx, 1, 2, true)
			return err
		},
		"demote an already blocked admin": func() error {
			a, _, _ := newAccess(withAdmin, true, 0)
			_, err := a.SetRoles(ctx, 1, 2, userOnly)
			return err
		},
		"unblock": func() error {
			a, _, _ := newAccess(withAdmin, true, 0)
			_, err := a.SetBlocked(ctx, 1, 2, false)
			return err
		},
	} {
		require.NoError(t, run(), name)
	}
}

func TestAdmin_WritesOnlyWhatIsAskedFor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, f, _ := newAccess(userOnly, true, 0)
	_, err := a.SetRoles(ctx, 1, 2, []sqlc.ProfileRole{"USER", "ADMIN", "USER"})
	require.NoError(t, err)
	require.Equal(t, sqlc.SetProfileAccessParams{ID: 2, Roles: withAdmin, Blocked: true}, *f.written)

	_, err = a.SetBlocked(ctx, 1, 2, false)
	require.NoError(t, err)
	require.Equal(t, sqlc.SetProfileAccessParams{ID: 2, Roles: userOnly, Blocked: false}, *f.written)
}

func TestAdmin_Refusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, f, _ := newAccess(userOnly, false, 1)
	_, err := a.SetBlocked(ctx, 2, 2, true)
	require.ErrorIs(t, err, ErrSelfBlock)
	_, err = a.SetBlocked(ctx, 1, 99, true)
	require.ErrorIs(t, err, ErrProfileNotFound)
	_, err = a.SetRoles(ctx, 1, 99, userOnly)
	require.ErrorIs(t, err, ErrProfileNotFound)
	require.Nil(t, f.written)
}

// The cached copy carries roles and the block: it goes with the change, also when
// the commit's fate is unknown.
func TestAdmin_DropsTheCachedCopy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	key := config.ProfileCacheKeyPrefix + "t"

	a, _, cache := newAccess(userOnly, false, 0)
	_, err := a.SetBlocked(ctx, 1, 2, true)
	require.NoError(t, err)
	require.Empty(t, cache.data[key])

	a, f, cache := newAccess(userOnly, false, 0)
	f.commitErr = errors.New("connection lost")
	_, err = a.SetBlocked(ctx, 1, 2, true)
	require.ErrorContains(t, err, "connection lost")
	require.Empty(t, cache.data[key])
}

// A request that read the row before a change must not cache it afterwards, and a
// profile edit racing with a block must not either.
func TestService_AReadBeforeAWriteDoesNotFillTheCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc, q, cache := newService()
	created, err := q.CreateProfile(ctx, "u")
	require.NoError(t, err)
	name := "n"
	_, _, err = svc.Update(ctx, created.ID, "u", UpdateParams{DisplayName: &name})
	require.NoError(t, err)

	svc.toCache(ctx, created, cache.AddString) // the late reader

	got, err := svc.FindOrCreateBySub(ctx, "u")
	require.NoError(t, err)
	require.Equal(t, &name, got.DisplayName)
	require.Empty(t, cache.data[config.ProfileCacheKeyPrefix+"u"], "an edit never writes a row into the cache")
}
