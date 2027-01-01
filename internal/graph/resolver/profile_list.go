package resolver

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/graph/model"
	"github.com/uxname/liteend-go/internal/profile"
)

// profileListParams turns the filter and order of both profile lists into the
// domain's terms, and names the order for the cursor.
func profileListParams(filter *model.ProfileFilter, by *model.ProfileOrder) (profile.ListParams, string, error) {
	// Newest first; ids grow with creation time.
	order := model.ProfileOrder{Field: model.ProfileSortFieldCreatedAt, Direction: model.SortDirectionDesc}
	if by != nil {
		order = *by
	}
	p := profile.ListParams{
		ByName: order.Field == model.ProfileSortFieldDisplayName,
		Desc:   order.Direction == model.SortDirectionDesc,
	}
	if filter != nil {
		p.Role = filter.Role
		if filter.Search != nil {
			p.Search = *filter.Search
		}
	}
	if utf8.RuneCountInString(p.Search) > config.ListSearchMaxLen || strings.ContainsRune(p.Search, 0) {
		return profile.ListParams{}, "", badInput("search is too long or holds a null character")
	}
	return p, string(order.Field) + " " + string(order.Direction), nil
}

func toAdminProfile(row profile.Listed) model.AdminProfile {
	return model.AdminProfile{
		ID:          strconv.FormatInt(int64(row.ID), 10),
		CreatedAt:   row.CreatedAt.Time,
		OidcSub:     row.OidcSub,
		DisplayName: row.DisplayName,
		Roles:       row.Roles,
		BlockedAt:   timeOrNil(row.BlockedAt),
	}
}

func adminProfile(p sqlc.Profile) *model.AdminProfile {
	out := toAdminProfile(profile.Listed{
		ID: p.ID, CreatedAt: p.CreatedAt, OidcSub: p.OidcSub,
		DisplayName: p.DisplayName, Roles: p.Roles, BlockedAt: p.BlockedAt,
	})
	return &out
}

// accessChange runs one admin change on the profile named by id for the caller.
func accessChange(
	ctx context.Context, id string, change func(actorID, id int32) (sqlc.Profile, error),
) (*model.AdminProfile, error) {
	actor, err := auth.Require(ctx)
	if err != nil {
		return nil, err
	}
	target, err := strconv.ParseInt(id, 10, 32)
	if err != nil {
		return nil, badInput("id is not a profile id")
	}
	p, err := change(actor.ID, int32(target))
	switch {
	case errors.Is(err, profile.ErrProfileNotFound):
		return nil, ClientError(err.Error(), "NOT_FOUND", http.StatusNotFound)
	case errors.Is(err, profile.ErrLastManager):
		return nil, ClientError(err.Error(), "LAST_ADMIN", http.StatusConflict)
	case errors.Is(err, profile.ErrSelfBlock):
		return nil, ClientError(err.Error(), "SELF_BLOCK", http.StatusConflict)
	case err != nil:
		return nil, err
	}
	return adminProfile(p), nil
}

func timeOrNil(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}
