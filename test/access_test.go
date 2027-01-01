//go:build integration

package test

import (
	"context"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/profile"
	appredis "github.com/uxname/liteend-go/internal/redis"
)

func as(sub string) map[string]string { return map[string]string{"x-mock-sub": sub} }

func errorCodeOf(t *testing.T, query string, vars map[string]any, headers map[string]string) any {
	t.Helper()
	errs := gqlErr(t, query, vars, headers)
	require.NotEmpty(t, errs, query)
	return errs[0]["extensions"].(map[string]any)["code"]
}

// onlyManagers makes exactly these profiles administrators and everyone else not.
func onlyManagers(t *testing.T, ids ...string) {
	t.Helper()
	database := testDB(t)
	_, err := database.Pool.Exec(t.Context(), "UPDATE profiles SET roles = '{USER}', blocked_at = NULL")
	require.NoError(t, err)
	for _, id := range ids {
		_, err = database.Pool.Exec(t.Context(), "UPDATE profiles SET roles = '{USER,ADMIN}' WHERE id = $1::int", id)
		require.NoError(t, err)
	}
	for _, sub := range []string{"acc-admin", "acc-user"} {
		dropCache(t, sub)
	}
}

func dropCache(t *testing.T, sub string) {
	t.Helper()
	cfg, err := config.Load()
	require.NoError(t, err)
	rdb, err := appredis.New(t.Context(), cfg)
	require.NoError(t, err)
	defer func() { _ = rdb.Close() }()
	require.NoError(t, rdb.Delete(t.Context(), config.ProfileCacheKeyPrefix+sub))
}

const (
	setRoles = `mutation($id:ID!,$r:[ProfileRole!]!){setProfileRoles(id:$id,roles:$r){roles}}`
	block    = `mutation($id:ID!){blockProfile(id:$id){blockedAt}}`
	unblock  = `mutation($id:ID!){unblockProfile(id:$id){blockedAt}}`
)

func TestAccess_ChangesApplyToTheVeryNextRequest(t *testing.T) {
	admin := seedProfile(t, "acc-admin", "")
	user := seedProfile(t, "acc-user", "")
	onlyManagers(t, admin)
	freshBudget(t)
	t.Cleanup(func() { freshBudget(t) })
	id := map[string]any{"id": user}
	promote := map[string]any{"id": user, "r": []string{"USER", "ADMIN"}}

	// A plain user may do none of it.
	for _, query := range []string{block, unblock} {
		require.Equal(t, "FORBIDDEN", errorCodeOf(t, query, id, as("acc-user")))
	}
	require.Equal(t, "FORBIDDEN", errorCodeOf(t, setRoles, promote, as("acc-user")))

	// Each read above and below fills the cache; each change must still show at once.
	permissions := func() []any {
		return gql(t, `{ me { permissions } }`, nil, as("acc-user"))["me"].(map[string]any)["permissions"].([]any)
	}
	require.Empty(t, permissions())
	gql(t, setRoles, promote, as("acc-admin"))
	require.Contains(t, permissions(), "PROFILES_MANAGE")
	gql(t, setRoles, map[string]any{"id": user, "r": []string{"USER"}}, as("acc-admin"))
	require.Empty(t, permissions())

	require.NotNil(t, gql(t, block, id, as("acc-admin"))["blockProfile"].(map[string]any)["blockedAt"])
	require.Equal(t, "ACCOUNT_BLOCKED", errorCodeOf(t, `{ me { id } }`, nil, as("acc-user")))
	require.Equal(t, "ACCOUNT_BLOCKED",
		errorCodeOf(t, `mutation{updateProfile(input:{bio:"x"}){id}}`, nil, as("acc-user")))
	gql(t, unblock, id, as("acc-admin"))
	require.Empty(t, permissions())

	self := map[string]any{"id": admin}
	require.Equal(t, "SELF_BLOCK", errorCodeOf(t, block, self, as("acc-admin")))
	require.Equal(t, "LAST_ADMIN",
		errorCodeOf(t, setRoles, map[string]any{"id": admin, "r": []string{"USER"}}, as("acc-admin")))
	require.Equal(t, "NOT_FOUND", errorCodeOf(t, block, map[string]any{"id": "999999"}, as("acc-admin")))
}

// Two admins removing each other at the same moment: one change must be refused.
// This goes past the API gate, which alone would often refuse the slower caller.
func TestAccess_ARaceLeavesOneManager(t *testing.T) {
	a := seedProfile(t, "race-a", "")
	b := seedProfile(t, "race-b", "")
	database := testDB(t)
	cfg, err := config.Load()
	require.NoError(t, err)
	rdb, err := appredis.New(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	admin := profile.NewAdmin(database.Queries, profile.DBTx(database), profile.New(database.Queries, rdb))
	idA, err := strconv.ParseInt(a, 10, 32)
	require.NoError(t, err)
	idB, err := strconv.ParseInt(b, 10, 32)
	require.NoError(t, err)

	demote := func(ctx context.Context, actor, id int32) error {
		_, err := admin.SetRoles(ctx, actor, id, []sqlc.ProfileRole{sqlc.ProfileRoleUSER})
		return err
	}
	block := func(ctx context.Context, actor, id int32) error {
		_, err := admin.SetBlocked(ctx, actor, id, true)
		return err
	}
	for name, change := range map[string][2]func(context.Context, int32, int32) error{
		"demote, demote": {demote, demote}, "block, block": {block, block}, "demote, block": {demote, block},
	} {
		for range 20 {
			onlyManagers(t, a, b)
			var wg sync.WaitGroup
			errs := make([]error, 2)
			start := make(chan struct{})
			for i, pair := range [][2]int64{{idA, idB}, {idB, idA}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs[i] = change[i](t.Context(), int32(pair[0]), int32(pair[1]))
				}()
			}
			close(start)
			wg.Wait()

			refused := 0
			for _, err := range errs {
				if err != nil {
					require.ErrorIs(t, err, profile.ErrLastManager, name)
					refused++
				}
			}
			require.Equal(t, 1, refused, name)
		}
	}
	onlyManagers(t)
}
