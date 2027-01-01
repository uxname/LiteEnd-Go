package auth

import (
	"context"
	"maps"
	"slices"

	"github.com/uxname/liteend-go/internal/db/sqlc"
)

// Permission names one thing a caller may do. Code asks for a permission, never
// for a role (ADR-0008).
type Permission string

const (
	// PermissionProfilesView allows listing other people's profiles.
	PermissionProfilesView Permission = "PROFILES_VIEW"
	// PermissionProfilesManage allows changing roles and blocking people.
	PermissionProfilesManage Permission = "PROFILES_MANAGE"
	// PermissionDevTools allows the echo, debug and translation utilities.
	PermissionDevTools Permission = "DEV_TOOLS"
)

// permissionRoles is the whole authorisation model: who holds each permission.
var permissionRoles = map[Permission][]sqlc.ProfileRole{ //nolint:gochecknoglobals // static table
	PermissionProfilesView:   {sqlc.ProfileRoleADMIN},
	PermissionProfilesManage: {sqlc.ProfileRoleADMIN},
	PermissionDevTools:       {sqlc.ProfileRoleADMIN},
}

func grants(roles []sqlc.ProfileRole, p Permission) bool {
	return slices.ContainsFunc(permissionRoles[p], func(r sqlc.ProfileRole) bool { return slices.Contains(roles, r) })
}

// RolesWith returns the roles that hold p.
func RolesWith(p Permission) []sqlc.ProfileRole { return slices.Clone(permissionRoles[p]) }

// PermissionsOf returns what the roles grant, sorted; never nil.
func PermissionsOf(roles []sqlc.ProfileRole) []Permission {
	granted := []Permission{}
	for _, p := range slices.Sorted(maps.Keys(permissionRoles)) {
		if grants(roles, p) {
			granted = append(granted, p)
		}
	}
	return granted
}

// RequirePermission returns the profile if one of its roles grants p, else an error.
func RequirePermission(ctx context.Context, p Permission) (*sqlc.Profile, error) {
	user, err := Require(ctx)
	if err != nil {
		return nil, err
	}
	if !grants(user.Roles, p) {
		return nil, ErrForbidden
	}
	return user, nil
}
