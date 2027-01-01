package resolver

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/uxname/liteend-go/internal/config"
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

func timeOrNil(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}
