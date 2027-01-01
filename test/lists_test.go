//go:build integration

package test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// seedProfile creates a profile the way a first sign-in does, then names it.
func seedProfile(t *testing.T, sub, name string) string {
	t.Helper()
	database := testDB(t)
	p, err := database.Queries.CreateProfile(t.Context(), sub)
	require.NoError(t, err)
	if name != "" {
		_, err = database.Pool.Exec(t.Context(), "UPDATE profiles SET display_name = $1 WHERE id = $2", name, p.ID)
		require.NoError(t, err)
	}
	return strconv.Itoa(int(p.ID))
}

// cursorWalk reads the whole list two entries at a time.
func cursorWalk(t *testing.T, search, field, direction string) []string {
	t.Helper()
	var ids []string
	var after any
	for range 20 {
		freshBudget(t)
		data := gql(t, `query($a:String,$s:String,$f:ProfileSortField!,$d:SortDirection!){
			profiles(first:2, after:$a, filter:{search:$s}, orderBy:{field:$f, direction:$d}){
				edges{node{id}} pageInfo{hasNextPage endCursor}}}`,
			map[string]any{"a": after, "s": search, "f": field, "d": direction}, nil)
		list := data["profiles"].(map[string]any)
		for _, e := range list["edges"].([]any) {
			ids = append(ids, e.(map[string]any)["node"].(map[string]any)["id"].(string))
		}
		info := list["pageInfo"].(map[string]any)
		if info["hasNextPage"] != true {
			return ids
		}
		after = info["endCursor"]
	}
	t.Fatal("the cursor does not move forward")
	return nil
}

func numberedPage(t *testing.T, page int, filter map[string]any, field, direction string) (ids []string, total int) {
	t.Helper()
	freshBudget(t)
	data := gql(t, `query($p:Int,$fi:ProfileFilter,$f:ProfileSortField!,$d:SortDirection!){
		profilePage(page:$p, pageSize:2, filter:$fi, orderBy:{field:$f, direction:$d}){items{id} total}}`,
		map[string]any{"p": page, "fi": filter, "f": field, "d": direction}, nil)
	out := data["profilePage"].(map[string]any)
	ids = []string{}
	for _, item := range out["items"].([]any) {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids, int(out["total"].(float64))
}

// Both ways of paging give every profile once, in the same order, also when sort
// keys are equal.
func TestProfileLists_BothWaysAgreeAcrossPages(t *testing.T) {
	amy := seedProfile(t, "walk-1", "amy")
	bobA := seedProfile(t, "walk-2", "Bob")
	bobB := seedProfile(t, "walk-3", "bob")
	bobC := seedProfile(t, "walk-4", "BOB")
	nameless := seedProfile(t, "walk-5", "")

	for _, tc := range []struct {
		field, direction string
		want             []string
	}{
		{"CREATED_AT", "ASC", []string{amy, bobA, bobB, bobC, nameless}},
		{"CREATED_AT", "DESC", []string{nameless, bobC, bobB, bobA, amy}},
		{"DISPLAY_NAME", "ASC", []string{nameless, amy, bobA, bobB, bobC}},
		{"DISPLAY_NAME", "DESC", []string{bobC, bobB, bobA, amy, nameless}},
	} {
		name := tc.field + " " + tc.direction
		require.Equal(t, tc.want, cursorWalk(t, "WALK-", tc.field, tc.direction), name)

		var paged []string
		for page := 1; page <= 3; page++ {
			ids, total := numberedPage(t, page, map[string]any{"search": "walk-"}, tc.field, tc.direction)
			require.Equal(t, 5, total, name)
			paged = append(paged, ids...)
		}
		require.Equal(t, tc.want, paged, name)
		ids, total := numberedPage(t, 4, map[string]any{"search": "walk-"}, tc.field, tc.direction)
		require.Empty(t, ids)
		require.Equal(t, 5, total)
	}
}

func TestProfileLists_FiltersAreLiteralAndCombine(t *testing.T) {
	percent := seedProfile(t, "filter-1", "100% sure")
	seedProfile(t, "filter-2", "100 sure")
	under := seedProfile(t, "filter-3", "a_b")
	seedProfile(t, "filter-4", "axb")
	_, err := testDB(t).Pool.Exec(t.Context(), "UPDATE profiles SET roles = '{USER,ADMIN}' WHERE id = $1::int", under)
	require.NoError(t, err)
	t.Cleanup(func() { resetRoles(t, under) })

	search := func(filter map[string]any) []string {
		ids, total := numberedPage(t, 1, filter, "CREATED_AT", "ASC")
		require.Equal(t, len(ids), total)
		return ids
	}
	require.Equal(t, []string{percent}, search(map[string]any{"search": "0% s"}))
	require.Equal(t, []string{under}, search(map[string]any{"search": "a_b"}))
	require.Equal(t, []string{under}, search(map[string]any{"search": "filter-", "role": "ADMIN"}))
	require.Empty(t, search(map[string]any{"search": "'; DROP TABLE profiles; --"}))
}

func TestProfileLists_AreRefusedWithoutThePermission(t *testing.T) {
	const sub = "list-plain-user"
	seedProfile(t, sub, "")
	freshBudget(t)
	for _, query := range []string{
		`{ profiles { edges { node { id } } } }`,
		`{ profilePage { total } }`,
	} {
		errs := gqlErr(t, query, nil, map[string]string{"x-mock-sub": sub})
		require.Equal(t, "FORBIDDEN", errs[0]["extensions"].(map[string]any)["code"], query)
	}
}
