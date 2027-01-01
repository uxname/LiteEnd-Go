package profile

import (
	"context"
	"fmt"
	"strings"

	"github.com/uxname/liteend-go/internal/db/sqlc"
)

// AdminQuerier is what the administrator's operations read and write.
type AdminQuerier interface {
	ListProfilesAsc(ctx context.Context, arg sqlc.ListProfilesAscParams) ([]sqlc.ListProfilesAscRow, error)
	ListProfilesDesc(ctx context.Context, arg sqlc.ListProfilesDescParams) ([]sqlc.ListProfilesDescRow, error)
	CountListedProfiles(ctx context.Context, arg sqlc.CountListedProfilesParams) (int64, error)
}

// Admin holds what an administrator does to other people's profiles.
type Admin struct{ q AdminQuerier }

// NewAdmin builds the administrator service.
func NewAdmin(q AdminQuerier) *Admin { return &Admin{q: q} }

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
