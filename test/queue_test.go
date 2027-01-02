//go:build integration

package test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	rootdb "github.com/uxname/liteend-go/db"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/queue"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// emptyDB creates a database of its own: the app's workers must not see the
// jobs of these tests, nor hold the queue leadership their queues need.
func emptyDB(t *testing.T, name string) *config.Config {
	t.Helper()
	cfg, err := config.Load()
	require.NoError(t, err)
	admin, err := db.New(t.Context(), cfg)
	require.NoError(t, err)
	defer admin.Close()
	_, err = admin.Pool.Exec(t.Context(), "CREATE DATABASE "+name)
	require.NoError(t, err)
	own := *cfg
	own.DatabaseName = name
	return &own
}

func migratedDB(t *testing.T, name string) *db.DB {
	t.Helper()
	cfg := emptyDB(t, name)
	require.NoError(t, db.Migrate(t.Context(), cfg, discard()))
	database, err := db.New(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(database.Close)
	return database
}

func newQueue(t *testing.T, database *db.DB, statsEvery time.Duration) *queue.Queue {
	t.Helper()
	q, err := queue.New(database, database, discard(), statsEvery)
	require.NoError(t, err)
	return q
}

func count(t *testing.T, database *db.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, database.Pool.QueryRow(t.Context(), query, args...).Scan(&n))
	return n
}

// A new profile and its welcome job are one transaction.
func TestProfileAndWelcomeJob_CommitOrRollBackTogether(t *testing.T) {
	t.Parallel()
	database := migratedDB(t, "welcome_tx")
	store := newQueue(t, database, time.Hour).ProfileStore()
	const profiles = "SELECT count(*) FROM profiles"
	const jobs = "SELECT count(*) FROM river_job WHERE kind = 'welcome'"
	rollback := errors.New("roll back")
	create := func(outcome error) error {
		return database.InTx(t.Context(), func(ctx context.Context, tx pgx.Tx, q *sqlc.Queries) error {
			_, err := store.CreateProfileTx(ctx, tx, q, "tx-sub")
			require.NoError(t, err)
			return outcome
		})
	}

	require.ErrorIs(t, create(rollback), rollback)
	require.Zero(t, count(t, database, profiles))
	require.Zero(t, count(t, database, jobs))

	require.NoError(t, create(nil))
	require.Equal(t, 1, count(t, database, profiles))
	require.Equal(t, 1, count(t, database, jobs))

	// The loser of a first-request race gets the same profile and adds no job.
	_, err := store.CreateProfile(t.Context(), "tx-sub")
	require.NoError(t, err)
	require.Equal(t, 1, count(t, database, jobs))
}

// The same message from the same user is queued once; another user's is not
// swallowed; a job that ran out of attempts can be enqueued again.
func TestAddTestJob_Deduplicates(t *testing.T) {
	t.Parallel()
	database := migratedDB(t, "dedup")
	q := newQueue(t, database, time.Hour)
	const jobs = "SELECT count(*) FROM river_job WHERE kind = 'test'"
	add := func(user int32) { require.NoError(t, q.AddTestJob(t.Context(), user, "m")) }

	add(1)
	add(1)
	require.Equal(t, 1, count(t, database, jobs))
	add(2)
	require.Equal(t, 2, count(t, database, jobs))
	require.Equal(t, 4, count(t, database, "SELECT min(max_attempts) FROM river_job"))

	_, err := database.Pool.Exec(t.Context(), "UPDATE river_job SET state = 'discarded', finalized_at = now()")
	require.NoError(t, err)
	add(1)
	require.Equal(t, 3, count(t, database, jobs))
}

// Two copies of the app declare the same periodic job; each period gets one.
func TestPeriodicJob_RunsOncePerSlot(t *testing.T) {
	t.Parallel()
	database := migratedDB(t, "periodic")
	const every = time.Second
	for range 2 {
		q := newQueue(t, database, every)
		require.NoError(t, q.Start(t.Context()))
		t.Cleanup(q.Stop)
	}
	const done = "SELECT count(*) FROM river_job WHERE kind = 'profile_stats' AND state = 'completed'"
	require.Eventually(t, func() bool { return count(t, database, done) >= 3 }, 30*time.Second, 100*time.Millisecond)

	// scheduled_at is the slot's nominal time, so no clock of the test's own,
	// which also counted the wait for a leader, is needed.
	require.Zero(t, count(t, database, "SELECT count(*) - count(DISTINCT floor(extract(epoch FROM scheduled_at))) "+
		"FROM river_job WHERE kind = 'profile_stats'"), "two jobs for one period")
}

// A job enqueued over HTTP runs on the app's worker and keeps the request's id.
func TestAddTestJob_RunsWithTheRequestID(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/graphql",
		strings.NewReader(`{"query":"mutation { addTestJob(message: \"e2e\") }"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", "req-e2e")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Contains(t, string(body), `"addTestJob":true`)

	cfg, err := config.Load()
	require.NoError(t, err)
	database, err := db.New(t.Context(), cfg)
	require.NoError(t, err)
	defer database.Close()
	require.Eventually(t, func() bool {
		return count(t, database, "SELECT count(*) FROM river_job WHERE kind = 'test' "+
			"AND state = 'completed' AND metadata->>'request_id' = 'req-e2e'") == 1
	}, 15*time.Second, 100*time.Millisecond)
}

// River's migrations apply to a database that already holds the template's data,
// and roll back without touching it.
func TestRiverMigrations_KeepExistingData(t *testing.T) {
	t.Parallel()
	cfg := emptyDB(t, "upgrade")
	sqlDB, err := sql.Open("pgx", cfg.DatabaseURL())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	migrations, err := fs.Sub(rootdb.Migrations, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations)
	require.NoError(t, err)

	const beforeRiver = 4
	_, err = provider.UpTo(context.Background(), beforeRiver)
	require.NoError(t, err)
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO profiles (oidc_sub) VALUES ('old');
		INSERT INTO uploads (filepath, original_filename, extension, size, mimetype, uploader_ip, uploader_profile_id)
		SELECT 'a.png', 'a.png', 'png', 1, 'image/png', '127.0.0.1', id FROM profiles`)
	require.NoError(t, err)

	for range 2 { // up, down, and up again
		_, err = provider.Up(t.Context())
		require.NoError(t, err)
		var n int
		require.NoError(t, sqlDB.QueryRowContext(t.Context(),
			"SELECT count(*) FROM uploads JOIN profiles p ON p.id = uploader_profile_id").Scan(&n))
		require.Equal(t, 1, n)
		_, err = provider.DownTo(t.Context(), beforeRiver)
		require.NoError(t, err)
	}
}

// doomedWorkerEnv names the database of the worker process that
// TestJobOfADeadWorker_RunsAgain kills.
const doomedWorkerEnv = "QUEUE_DOOMED_WORKER_DB"

// runDoomedWorker works jobs until it is killed. TestMain calls it in the child.
func runDoomedWorker(name string) {
	cfg, err := config.Load()
	must(err)
	cfg.DatabaseName = name
	database, err := db.New(context.Background(), cfg)
	must(err)
	q, err := queue.New(database, database, discard(), time.Hour)
	must(err)
	must(q.Start(context.Background()))
	select {}
}

// A process killed in the middle of a job leaves the row "running"; another copy
// takes it back once RescueAfter has passed. The wait is skipped by moving the
// attempt into the past, and by dropping the dead leader's lease.
func TestJobOfADeadWorker_RunsAgain(t *testing.T) {
	t.Parallel()
	const name = "dead_worker"
	database := migratedDB(t, name)
	q := newQueue(t, database, time.Hour)
	require.NoError(t, q.AddTestJob(t.Context(), 1, "m"))
	const inState = "SELECT count(*) FROM river_job WHERE kind = 'test' AND state = $1"

	doomed := exec.Command(os.Args[0])
	doomed.Env = append(os.Environ(), doomedWorkerEnv+"="+name)
	require.NoError(t, doomed.Start())
	t.Cleanup(func() { _ = doomed.Process.Kill() })
	require.Eventually(t, func() bool { return count(t, database, inState, "running") == 1 },
		30*time.Second, 20*time.Millisecond)
	require.NoError(t, doomed.Process.Kill())
	_ = doomed.Wait()
	require.Equal(t, 1, count(t, database, inState, "running"), "the dead worker's job stays running")

	_, err := database.Pool.Exec(t.Context(),
		"UPDATE river_job SET attempted_at = attempted_at - make_interval(secs => $1) WHERE kind = 'test'",
		(queue.RescueAfter + time.Second).Seconds())
	require.NoError(t, err)
	// Only the leader rescues, and the dead process still holds that lease.
	_, err = database.Pool.Exec(t.Context(), "DELETE FROM river_leader")
	require.NoError(t, err)
	require.NoError(t, q.Start(t.Context()))
	t.Cleanup(q.Stop)

	require.Eventually(t, func() bool {
		// The retry delay of the test job (15-45 s) is skipped the same way.
		_, err := database.Pool.Exec(t.Context(), "UPDATE river_job SET scheduled_at = now() WHERE state = 'retryable'")
		require.NoError(t, err)
		return count(t, database, inState, "completed") == 1
	}, time.Minute, 200*time.Millisecond)
	require.Equal(t, 2, count(t, database, "SELECT attempt FROM river_job WHERE kind = 'test'"))
}

// Enqueueing uses the requests' pool, so a queue that holds every connection of
// its own does not stop the API.
func TestEnqueue_DoesNotWaitForTheQueuePool(t *testing.T) {
	t.Parallel()
	api := migratedDB(t, "own_pool")
	cfg, err := config.Load()
	require.NoError(t, err)
	cfg.DatabaseName, cfg.DBPoolMax = "own_pool", 1
	own, err := db.New(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(own.Close)
	q, err := queue.New(api, own, discard(), time.Hour)
	require.NoError(t, err)

	held, err := own.Pool.Acquire(t.Context())
	require.NoError(t, err)
	defer held.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, q.AddTestJob(ctx, 1, "m"))
}
