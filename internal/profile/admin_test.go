package profile_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/profile"
)

type fakeList struct {
	asc   sqlc.ListProfilesAscParams
	desc  sqlc.ListProfilesDescParams
	count sqlc.CountListedProfilesParams
	err   error
}

func (f *fakeList) ListProfilesAsc(
	_ context.Context, arg sqlc.ListProfilesAscParams,
) ([]sqlc.ListProfilesAscRow, error) {
	f.asc = arg
	return []sqlc.ListProfilesAscRow{{ID: 1}}, f.err
}

func (f *fakeList) ListProfilesDesc(
	_ context.Context, arg sqlc.ListProfilesDescParams,
) ([]sqlc.ListProfilesDescRow, error) {
	f.desc = arg
	return []sqlc.ListProfilesDescRow{{ID: 2}}, f.err
}

func (f *fakeList) CountListedProfiles(_ context.Context, arg sqlc.CountListedProfilesParams) (int64, error) {
	f.count = arg
	return 3, f.err
}

func TestAdminList_PicksTheDirectionAndPassesTheWindow(t *testing.T) {
	t.Parallel()
	f := &fakeList{}
	a := profile.NewAdmin(f, nil, nil)
	after := int32(9)
	p := profile.ListParams{ByName: true, AfterID: &after, AfterKey: "bob", Offset: 40, Limit: 21}

	rows, err := a.List(context.Background(), p)
	require.NoError(t, err)
	require.Equal(t, int32(1), rows[0].ID)
	require.Equal(t, sqlc.ListProfilesAscParams{
		ByName: true, AfterID: &after, AfterKey: "bob", RowOffset: 40, RowLimit: 21,
	}, f.asc)

	p.Desc = true
	rows, err = a.List(context.Background(), p)
	require.NoError(t, err)
	require.Equal(t, int32(2), rows[0].ID)
	require.Equal(t, int32(21), f.desc.RowLimit)
}

// % and _ are wildcards to ILIKE: a search for them must not match everything.
func TestAdminList_SearchIsTakenLiterally(t *testing.T) {
	t.Parallel()
	f := &fakeList{}
	a := profile.NewAdmin(f, nil, nil)
	filter := profile.Filter{Search: `50%_a\b`}

	_, err := a.List(context.Background(), profile.ListParams{Filter: filter})
	require.NoError(t, err)
	n, err := a.Count(context.Background(), filter)
	require.NoError(t, err)
	require.Equal(t, int64(3), n)
	require.Equal(t, `%50\%\_a\\b%`, *f.asc.Pattern)
	require.Equal(t, f.asc.Pattern, f.count.Pattern, "the total counts what the list shows")

	_, err = a.Count(context.Background(), profile.Filter{})
	require.NoError(t, err)
	require.Nil(t, f.count.Pattern, "no search, no condition")
}

func TestAdminList_Errors(t *testing.T) {
	t.Parallel()
	a := profile.NewAdmin(&fakeList{err: errors.New("db down")}, nil, nil)
	_, err := a.List(context.Background(), profile.ListParams{})
	require.ErrorContains(t, err, "db down")
	_, err = a.List(context.Background(), profile.ListParams{Desc: true})
	require.ErrorContains(t, err, "db down")
	_, err = a.Count(context.Background(), profile.Filter{})
	require.ErrorContains(t, err, "db down")
}
