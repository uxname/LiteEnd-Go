package resolver_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/graph/model"
	"github.com/uxname/liteend-go/internal/graph/resolver"
	"github.com/uxname/liteend-go/internal/profile"
)

// fakeAdmin records what the resolvers ask for and answers with rows.
type fakeAdmin struct {
	rows   []profile.Listed
	total  int64
	asked  profile.ListParams
	filter profile.Filter
	err    error

	actor, target int32
	blocked       bool
}

func (f *fakeAdmin) List(_ context.Context, p profile.ListParams) ([]profile.Listed, error) {
	f.asked = p
	return f.rows[:min(len(f.rows), int(p.Limit))], f.err
}

func (f *fakeAdmin) Count(_ context.Context, filter profile.Filter) (int64, error) {
	f.filter = filter
	return f.total, f.err
}

func listed(ids ...int32) []profile.Listed {
	rows := make([]profile.Listed, len(ids))
	for i, id := range ids {
		rows[i] = profile.Listed{ID: id, OidcSub: "sub", SortKey: "name"}
	}
	return rows
}

func listResolver(f *fakeAdmin) *resolver.Resolver {
	return &resolver.Resolver{Admin: f, Log: discardLog()}
}

func order(field model.ProfileSortField, dir model.SortDirection) *model.ProfileOrder {
	return &model.ProfileOrder{Field: field, Direction: dir}
}

func TestProfiles_DefaultsToTwentyNewestFirst(t *testing.T) {
	t.Parallel()
	f := &fakeAdmin{}
	out, err := listResolver(f).Query().Profiles(adminCtx(), nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, profile.ListParams{Desc: true, Limit: 21}, f.asked, "one extra row tells hasNextPage")
	require.Empty(t, out.Edges)
	require.NotNil(t, out.Edges)
	require.False(t, out.PageInfo.HasNextPage)
	require.Nil(t, out.PageInfo.EndCursor)
}

func TestProfiles_FollowsItsOwnCursor(t *testing.T) {
	t.Parallel()
	f := &fakeAdmin{rows: listed(5, 4, 3)}
	r := listResolver(f)
	byName := order(model.ProfileSortFieldDisplayName, model.SortDirectionAsc)
	search := "al"
	role := sqlc.ProfileRoleADMIN
	first := 2

	page, err := r.Query().Profiles(adminCtx(), &first, nil, &model.ProfileFilter{Search: &search, Role: &role}, byName)
	require.NoError(t, err)
	require.Len(t, page.Edges, 2)
	require.True(t, page.PageInfo.HasNextPage)
	require.Equal(t, page.Edges[1].Cursor, *page.PageInfo.EndCursor)
	require.Equal(t, profile.Filter{Search: "al", Role: &role}, f.asked.Filter)

	f.rows = listed(3)
	next, err := r.Query().Profiles(adminCtx(), &first, page.PageInfo.EndCursor, nil, byName)
	require.NoError(t, err)
	require.Equal(t, int32(4), *f.asked.AfterID)
	require.Equal(t, "name", f.asked.AfterKey)
	require.True(t, f.asked.ByName)
	require.False(t, f.asked.Desc)
	require.False(t, next.PageInfo.HasNextPage)
}

// A cursor is a place in one order: used with another it would skip or repeat rows.
func TestProfiles_RefusesAForeignOrBrokenCursor(t *testing.T) {
	t.Parallel()
	f := &fakeAdmin{rows: listed(1)}
	r := listResolver(f)
	page, err := r.Query().Profiles(adminCtx(), nil, nil, nil, order(model.ProfileSortFieldDisplayName, model.SortDirectionAsc))
	require.NoError(t, err)
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

	for name, after := range map[string]string{
		"another order":   *page.PageInfo.EndCursor,
		"not base64":      "!!!",
		"not json":        enc("nope"),
		"a null byte":     enc(`{"o":"CREATED_AT DESC","k":"\u0000","i":1}`),
		"far too long":    strings.Repeat("a", 5000),
		"an empty string": "",
	} {
		_, err = r.Query().Profiles(adminCtx(), nil, &after, nil, nil)
		require.Equal(t, "BAD_USER_INPUT", errorCode(t, err), name)
	}
}

func TestLists_PageSizeIsLimited(t *testing.T) {
	t.Parallel()
	r := listResolver(&fakeAdmin{})
	for _, n := range []int{-1, 0, 101, 1 << 40} {
		_, err := r.Query().Profiles(adminCtx(), &n, nil, nil, nil)
		require.Equal(t, "BAD_USER_INPUT", errorCode(t, err), "first %d", n)
		_, err = r.Query().ProfilePage(adminCtx(), nil, &n, nil, nil)
		require.Equal(t, "BAD_USER_INPUT", errorCode(t, err), "pageSize %d", n)
	}
	for _, n := range []int{1, 100} {
		_, err := r.Query().Profiles(adminCtx(), &n, nil, nil, nil)
		require.NoError(t, err)
	}
}

func TestLists_SearchIsLimited(t *testing.T) {
	t.Parallel()
	r := listResolver(&fakeAdmin{})
	for _, search := range []string{strings.Repeat("ю", 101), "a\x00"} {
		_, err := r.Query().Profiles(adminCtx(), nil, nil, &model.ProfileFilter{Search: &search}, nil)
		require.Equal(t, "BAD_USER_INPUT", errorCode(t, err))
		_, err = r.Query().ProfilePage(adminCtx(), nil, nil, &model.ProfileFilter{Search: &search}, nil)
		require.Equal(t, "BAD_USER_INPUT", errorCode(t, err))
	}
}

func TestProfilePage_NumbersAndTotals(t *testing.T) {
	t.Parallel()
	f := &fakeAdmin{rows: listed(5, 4), total: 42}
	r := listResolver(f)
	page, size := 3, 10

	out, err := r.Query().ProfilePage(adminCtx(), &page, &size, nil, nil)
	require.NoError(t, err)
	require.Equal(t, profile.ListParams{Desc: true, Limit: 10, Offset: 20}, f.asked)
	require.Len(t, out.Items, 2)
	require.Equal(t, 42, out.Total)
	require.Equal(t, 3, out.Page)
	require.Equal(t, 10, out.PageSize)

	out, err = r.Query().ProfilePage(adminCtx(), nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, out.Page)
	require.Equal(t, 20, out.PageSize)

	for _, bad := range []int{0, -1, 1 << 40} {
		_, err = r.Query().ProfilePage(adminCtx(), &bad, nil, nil, nil)
		require.Equal(t, "BAD_USER_INPUT", errorCode(t, err), "page %d", bad)
	}
}

func TestLists_StoreErrors(t *testing.T) {
	t.Parallel()
	r := listResolver(&fakeAdmin{err: errors.New("db down")})
	_, err := r.Query().Profiles(adminCtx(), nil, nil, nil, nil)
	require.Error(t, err)
	_, err = r.Query().ProfilePage(adminCtx(), nil, nil, nil, nil)
	require.Error(t, err)
}

// A query sent with GET can hold raw bytes that Postgres refuses as text.
func TestProfiles_RejectASearchThatIsNotText(t *testing.T) {
	t.Parallel()
	for _, search := range []string{"a\x00b", "a\xffb"} {
		_, err := listResolver(&fakeAdmin{}).Query().
			ProfilePage(adminCtx(), nil, nil, &model.ProfileFilter{Search: &search}, nil)
		require.Equal(t, "BAD_USER_INPUT", errorCode(t, err), "%q", search)
	}
}
