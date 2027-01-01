//go:build integration

package test

import (
	"context"
	"net"
	"os"
	"testing"

	goredis "github.com/redis/go-redis/v9"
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

// freshBudget empties the suite's rate budgets: every request comes from one
// address, and the list tests alone would spend the minute's allowance.
func freshBudget(t *testing.T) {
	t.Helper()
	rdb := goredis.NewClient(&goredis.Options{Addr: net.JoinHostPort(os.Getenv("REDIS_HOST"), os.Getenv("REDIS_PORT"))})
	defer func() { _ = rdb.Close() }()
	keys, err := rdb.Keys(context.Background(), "*rl:auth:*").Result()
	require.NoError(t, err)
	if len(keys) > 0 {
		require.NoError(t, rdb.Del(context.Background(), keys...).Err())
	}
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
