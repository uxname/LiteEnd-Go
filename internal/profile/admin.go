package profile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/db"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/logger"
)

// AdminQuerier is what the administrator's operations read and write.
type AdminQuerier interface {
	ListProfilesAsc(ctx context.Context, arg sqlc.ListProfilesAscParams) ([]sqlc.ListProfilesAscRow, error)
	ListProfilesDesc(ctx context.Context, arg sqlc.ListProfilesDescParams) ([]sqlc.ListProfilesDescRow, error)
	CountListedProfiles(ctx context.Context, arg sqlc.CountListedProfilesParams) (int64, error)
}

// AccessTx is what a role or block change does, all inside one transaction.
type AccessTx interface {
	LockAccessChanges(ctx context.Context) error
	GetProfileForUpdate(ctx context.Context, id int32) (sqlc.Profile, error)
	CountOtherManagers(ctx context.Context, arg sqlc.CountOtherManagersParams) (int64, error)
	SetProfileAccess(ctx context.Context, arg sqlc.SetProfileAccessParams) (sqlc.Profile, error)
}

// Transactor runs fn in one transaction, committed when fn returns nil.
type Transactor func(ctx context.Context, fn func(context.Context, AccessTx) error) error

// DBTx is the Transactor of a real database.
func DBTx(database *db.DB) Transactor {
	return func(ctx context.Context, fn func(context.Context, AccessTx) error) error {
		return database.InTx(ctx, func(ctx context.Context, _ pgx.Tx, q *sqlc.Queries) error {
			return fn(ctx, q)
		})
	}
}

var (
	// ErrLastManager refuses a change that would leave nobody able to manage profiles.
	ErrLastManager = errors.New("the last administrator cannot be demoted or blocked")
	// ErrSelfBlock refuses blocking oneself.
	ErrSelfBlock = errors.New("you cannot block yourself")
)

// Admin holds what an administrator does to other people's profiles. Who may call
// it is decided at the API (internal/graph/access.go).
type Admin struct {
	q     AdminQuerier
	tx    Transactor
	cache *Service
}

// NewAdmin builds the administrator service; profiles is whose cache a change drops.
func NewAdmin(q AdminQuerier, tx Transactor, profiles *Service) *Admin {
	return &Admin{q: q, tx: tx, cache: profiles}
}

// SetRoles replaces a profile's roles.
func (a *Admin) SetRoles(ctx context.Context, actorID, id int32, roles []sqlc.ProfileRole) (sqlc.Profile, error) {
	roles = slices.Compact(slices.Sorted(slices.Values(roles)))
	p, err := a.change(ctx, id, func(p *sqlc.Profile) { p.Roles = roles })
	if err == nil {
		logger.From(ctx).Info("profile_roles_changed", "actorId", actorID, "profileId", id, "roles", roles)
	}
	return p, err
}

// SetBlocked blocks or unblocks a profile.
func (a *Admin) SetBlocked(ctx context.Context, actorID, id int32, blocked bool) (sqlc.Profile, error) {
	if blocked && actorID == id {
		return sqlc.Profile{}, ErrSelfBlock
	}
	p, err := a.change(ctx, id, func(p *sqlc.Profile) { p.BlockedAt.Valid = blocked })
	if err == nil {
		logger.From(ctx).Info("profile_block_changed", "actorId", actorID, "profileId", id, "blocked", blocked)
	}
	return p, err
}

// manages reports whether the person can manage profiles right now.
func manages(p sqlc.Profile) bool {
	return !p.BlockedAt.Valid && slices.Contains(auth.PermissionsOf(p.Roles), auth.PermissionProfilesManage)
}

// change applies edit to the roles and block of one profile, unless that would
// leave nobody able to manage profiles.
func (a *Admin) change(ctx context.Context, id int32, edit func(*sqlc.Profile)) (sqlc.Profile, error) {
	var sub string
	var out sqlc.Profile
	// The cached copy goes even when the commit fails: it may have gone through.
	defer func() {
		if sub != "" {
			a.cache.expire(ctx, sub)
		}
	}()
	err := a.tx(ctx, func(ctx context.Context, q AccessTx) error {
		if err := q.LockAccessChanges(ctx); err != nil {
			return fmt.Errorf("lock access changes: %w", err)
		}
		current, err := q.GetProfileForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProfileNotFound
		}
		if err != nil {
			return fmt.Errorf("get profile: %w", err)
		}
		next := current
		edit(&next)
		if manages(current) && !manages(next) {
			others, err := q.CountOtherManagers(ctx, sqlc.CountOtherManagersParams{
				ID: id, Roles: auth.RolesWith(auth.PermissionProfilesManage),
			})
			if err != nil {
				return fmt.Errorf("count managers: %w", err)
			}
			if others == 0 {
				return ErrLastManager
			}
		}
		sub = current.OidcSub
		out, err = q.SetProfileAccess(ctx, sqlc.SetProfileAccessParams{
			ID: id, Roles: next.Roles, Blocked: next.BlockedAt.Valid,
		})
		if err != nil {
			return fmt.Errorf("set access: %w", err)
		}
		return nil
	})
	if err != nil {
		return sqlc.Profile{}, err
	}
	return out, nil
}

// Filter narrows a list; the zero value matches every profile.
type Filter struct {
	// Search is a part of the display name or the OIDC subject, taken literally.
	Search string
	Role   *sqlc.ProfileRole
}

// ListParams is one window of the profiles list. The order is (sort key, id): the
// sort key is the lower-cased display name with ByName, empty without it.
type ListParams struct {
	Filter
	ByName bool
	Desc   bool
	// AfterID and AfterKey start after that entry (a cursor page).
	AfterID  *int32
	AfterKey string
	// Offset skips entries (a numbered page).
	Offset int32
	Limit  int32
}

// Listed is one profile of a list.
type Listed = sqlc.ListProfilesAscRow

// pattern is the ILIKE pattern of a search, its own wildcards escaped; nil matches all.
func (f Filter) pattern() *string {
	if f.Search == "" {
		return nil
	}
	p := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(f.Search) + "%"
	return &p
}

// List returns one window of the profiles.
func (a *Admin) List(ctx context.Context, p ListParams) ([]Listed, error) {
	arg := sqlc.ListProfilesAscParams{
		ByName: p.ByName, Role: p.Role, Pattern: p.pattern(),
		AfterID: p.AfterID, AfterKey: p.AfterKey, RowOffset: p.Offset, RowLimit: p.Limit,
	}
	if !p.Desc {
		rows, err := a.q.ListProfilesAsc(ctx, arg)
		if err != nil {
			return nil, fmt.Errorf("list profiles: %w", err)
		}
		return rows, nil
	}
	rows, err := a.q.ListProfilesDesc(ctx, sqlc.ListProfilesDescParams(arg))
	if err != nil {
		return nil, fmt.Errorf("list profiles: %w", err)
	}
	out := make([]Listed, len(rows))
	for i, row := range rows {
		out[i] = Listed(row)
	}
	return out, nil
}

// Count returns how many profiles match the filter.
func (a *Admin) Count(ctx context.Context, f Filter) (int64, error) {
	n, err := a.q.CountListedProfiles(ctx, sqlc.CountListedProfilesParams{Role: f.Role, Pattern: f.pattern()})
	if err != nil {
		return 0, fmt.Errorf("count profiles: %w", err)
	}
	return n, nil
}
