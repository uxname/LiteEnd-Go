package auth

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/db/sqlc"
)

func TestPermissionsOf(t *testing.T) {
	t.Parallel()
	all := []Permission{PermissionDevTools, PermissionProfilesManage, PermissionProfilesView}
	for _, tc := range []struct {
		roles []sqlc.ProfileRole
		want  []Permission
	}{
		{nil, []Permission{}},
		{[]sqlc.ProfileRole{sqlc.ProfileRoleUSER}, []Permission{}},
		{[]sqlc.ProfileRole{sqlc.ProfileRoleADMIN}, all},
		{[]sqlc.ProfileRole{sqlc.ProfileRoleUSER, sqlc.ProfileRoleADMIN}, all},
	} {
		require.Equal(t, tc.want, PermissionsOf(tc.roles), "roles %v", tc.roles)
	}
}

func TestRequirePermission(t *testing.T) {
	t.Parallel()
	admin := WithUser(context.Background(), &sqlc.Profile{ID: 1, Roles: []sqlc.ProfileRole{sqlc.ProfileRoleADMIN}})
	user := WithUser(context.Background(), &sqlc.Profile{ID: 2, Roles: []sqlc.ProfileRole{sqlc.ProfileRoleUSER}})

	got, err := RequirePermission(admin, PermissionProfilesManage)
	require.NoError(t, err)
	require.Equal(t, int32(1), got.ID)
	_, err = RequirePermission(user, PermissionProfilesManage)
	require.ErrorIs(t, err, ErrForbidden)
	_, err = RequirePermission(admin, Permission("NOBODY_HAS_THIS"))
	require.ErrorIs(t, err, ErrForbidden)
	_, err = RequirePermission(context.Background(), PermissionProfilesView)
	require.ErrorIs(t, err, ErrUnauthenticated)
	blocked := context.WithValue(context.Background(), refusalKey{}, ErrBlocked)
	_, err = RequirePermission(blocked, PermissionProfilesView)
	require.ErrorIs(t, err, ErrBlocked)
}
