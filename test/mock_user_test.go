//go:build integration

package test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/app"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db"
	"github.com/uxname/liteend-go/internal/profile"
)

// storedMockRoles is the roles column of the mock user's row.
func storedMockRoles(t *testing.T, database *db.DB) string {
	t.Helper()
	var roles string
	require.NoError(t, database.Pool.QueryRow(t.Context(),
		"SELECT roles::text FROM profiles WHERE oidc_sub = $1", profile.MockSub).Scan(&roles))
	return roles
}

func demoteMockUser(t *testing.T, database *db.DB) {
	t.Helper()
	_, err := database.Pool.Exec(t.Context(), "UPDATE profiles SET roles = '{USER}' WHERE oidc_sub = $1", profile.MockSub)
	require.NoError(t, err)
	dropCache(t, profile.MockSub)
}

// The built-in administrator of development is one in the database too: the
// list shows it, and promoting someone and undoing it is not LAST_ADMIN.
func TestMockUser_IsAStoredAdministrator(t *testing.T) {
	other := seedProfile(t, "mock-peer", "")
	onlyManagers(t)
	freshBudget(t)
	t.Cleanup(func() { freshBudget(t) })
	gql(t, `{ me { id } }`, nil, nil)
	demoteMockUser(t, testDB(t))

	gql(t, setRoles, map[string]any{"id": other, "r": []string{"USER", "ADMIN"}}, nil)
	require.Contains(t, storedMockRoles(t, testDB(t)), "ADMIN")
	gql(t, setRoles, map[string]any{"id": other, "r": []string{"USER"}}, nil)
}

// productionServer assembles the app as a production deployment would.
func productionServer(t *testing.T) *httptest.Server {
	t.Helper()
	t.Setenv("NODE_ENV", "production")
	t.Setenv("OIDC_MOCK_ENABLED", "false")
	t.Setenv("ADMIN_PASSWORD", "not-the-default-password")
	cfg, err := config.Load()
	require.NoError(t, err)
	instance, err := app.Build(context.Background(), cfg, discard())
	require.NoError(t, err)
	t.Cleanup(instance.Close)
	srv := httptest.NewServer(instance.Server.Router())
	t.Cleanup(srv.Close)
	return srv
}

func postGraphQL(t *testing.T, url, query string, headers map[string]string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/graphql",
		strings.NewReader(`{"query":"`+query+`"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

// The mock user's roles are a development convenience: production grants none.
func TestProduction_NeverGrantsTheMockUserARole(t *testing.T) {
	freshBudget(t)
	gql(t, `{ me { id } }`, nil, nil)
	database := testDB(t)
	demoteMockUser(t, database)
	srv := productionServer(t)

	for _, headers := range []map[string]string{nil, as(profile.MockSub)} {
		require.Contains(t, postGraphQL(t, srv.URL, "{ me { id } }", headers), "UNAUTHENTICATED")
	}
	require.Equal(t, "{USER}", storedMockRoles(t, database))

	require.Contains(t, postGraphQL(t, srv.URL, "{ __schema { types { name } } }", nil), "INTROSPECTION_DISABLED")

	t.Setenv("OIDC_MOCK_ENABLED", "true")
	_, err := config.Load()
	require.ErrorContains(t, err, "OIDC_MOCK_ENABLED")
}
