//go:build integration

package test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db"
)

// testDB opens the suite's database for what the API does not offer.
func testDB(t *testing.T) *db.DB {
	t.Helper()
	cfg, err := config.Load()
	require.NoError(t, err)
	database, err := db.New(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(database.Close)
	return database
}

// resetRoles leaves a seeded profile a plain user again: the database is shared.
func resetRoles(t *testing.T, id string) {
	t.Helper()
	cfg, err := config.Load()
	require.NoError(t, err)
	database, err := db.New(context.Background(), cfg)
	require.NoError(t, err)
	defer database.Close()
	_, err = database.Pool.Exec(context.Background(),
		"UPDATE profiles SET roles = '{USER}', blocked_at = NULL WHERE id = $1::int", id)
	require.NoError(t, err)
}
