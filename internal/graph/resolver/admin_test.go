package resolver_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/profile"
)

func (f *fakeAdmin) SetRoles(_ context.Context, actorID, id int32, roles []sqlc.ProfileRole) (sqlc.Profile, error) {
	f.actor, f.target = actorID, id
	return sqlc.Profile{ID: id, OidcSub: "t", Roles: roles}, f.err
}

func (f *fakeAdmin) SetBlocked(_ context.Context, actorID, id int32, blocked bool) (sqlc.Profile, error) {
	f.actor, f.target, f.blocked = actorID, id, blocked
	return sqlc.Profile{ID: id, OidcSub: "t"}, f.err
}

func TestAccessMutations_PassTheCallerAndTheTarget(t *testing.T) {
	t.Parallel()
	f := &fakeAdmin{}
	r := listResolver(f)
	roles := []sqlc.ProfileRole{sqlc.ProfileRoleUSER}

	out, err := r.Mutation().SetProfileRoles(adminCtx(), "7", roles)
	require.NoError(t, err)
	require.Equal(t, "7", out.ID)
	require.Equal(t, roles, out.Roles)
	require.Equal(t, []int32{1, 7}, []int32{f.actor, f.target})

	_, err = r.Mutation().BlockProfile(adminCtx(), "8")
	require.NoError(t, err)
	require.True(t, f.blocked)
	require.Equal(t, int32(8), f.target)
	_, err = r.Mutation().UnblockProfile(adminCtx(), "8")
	require.NoError(t, err)
	require.False(t, f.blocked)
}

func TestAccessMutations_Refusals(t *testing.T) {
	t.Parallel()
	roles := []sqlc.ProfileRole{sqlc.ProfileRoleUSER}
	for _, id := range []string{"", "x", "99999999999"} {
		_, err := listResolver(&fakeAdmin{}).Mutation().BlockProfile(adminCtx(), id)
		require.Equal(t, "BAD_USER_INPUT", errorCode(t, err), id)
	}
	_, err := listResolver(&fakeAdmin{}).Mutation().SetProfileRoles(adminCtx(), "7", nil)
	require.Equal(t, "BAD_USER_INPUT", errorCode(t, err))

	for want, domain := range map[string]error{
		"NOT_FOUND":  profile.ErrProfileNotFound,
		"LAST_ADMIN": profile.ErrLastManager,
		"SELF_BLOCK": profile.ErrSelfBlock,
	} {
		r := listResolver(&fakeAdmin{err: domain})
		_, err := r.Mutation().SetProfileRoles(adminCtx(), "7", roles)
		require.Equal(t, want, errorCode(t, err))
		_, err = r.Mutation().BlockProfile(adminCtx(), "7")
		require.Equal(t, want, errorCode(t, err))
	}
	// The layers below wrap errors for the log; the client gets the refusal only.
	_, err = listResolver(&fakeAdmin{err: fmt.Errorf("transaction: %w", profile.ErrLastManager)}).
		Mutation().BlockProfile(adminCtx(), "7")
	require.EqualError(t, err, "input: "+profile.ErrLastManager.Error())
	require.Equal(t, "LAST_ADMIN", errorCode(t, err))
	boom := errors.New("db down")
	_, err = listResolver(&fakeAdmin{err: boom}).Mutation().UnblockProfile(adminCtx(), "7")
	require.ErrorIs(t, err, boom, "an unexpected error stays ours")
}
