package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"regexp"
	"strconv"
	"testing"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	rootdb "github.com/uxname/liteend-go/db"
	"github.com/uxname/liteend-go/internal/logger"
)

func testJob(attempt int, message string) *river.Job[TestJobArgs] {
	return &river.Job[TestJobArgs]{
		JobRow: &rivertype.JobRow{Attempt: attempt},
		Args:   TestJobArgs{Message: message},
	}
}

func jsonLog(buf *bytes.Buffer) *slog.Logger { return slog.New(slog.NewJSONHandler(buf, nil)) }

// A job past its deadline or cancelled stops, and River must learn it did not finish.
func TestTestWorker_StopsWhenCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, (&testWorker{}).Work(ctx, testJob(1, "hi")), context.Canceled)
}

// The worker logs the job, not the user's text.
func TestTestWorker_DoesNotLogTheMessage(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	ctx := logger.Into(t.Context(), jsonLog(&logs))

	require.NoError(t, (&testWorker{}).Work(ctx, testJob(1, "secret message")))
	require.NotContains(t, logs.String(), "secret message")
	require.Contains(t, logs.String(), `"message_len":14`)
}

func TestTestWorker_RetryDelayGrows(t *testing.T) {
	t.Parallel()
	for attempt, bounds := range map[int][2]time.Duration{1: {15, 45}, 2: {16, 75}, 3: {31, 121}} {
		wait := time.Until((&testWorker{}).NextRetry(testJob(attempt, "")))
		require.Greater(t, wait, (bounds[0]-1)*time.Second, attempt)
		require.Less(t, wait, bounds[1]*time.Second, attempt)
	}
}

// A job enqueued by a request is traceable back to it: the id goes into the
// job's metadata on insert and onto every line the job logs.
func TestJobContext_CorrelatesToTheEnqueueingRequest(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	m := &jobContext{log: jsonLog(&logs)}

	params := []*rivertype.JobInsertParams{{Metadata: []byte(`{"kept":1}`)}}
	ctx := context.WithValue(t.Context(), chimw.RequestIDKey, "req-7")
	_, err := m.InsertMany(ctx, params, func(context.Context) ([]*rivertype.JobInsertResult, error) { return nil, nil })
	require.NoError(t, err)
	require.JSONEq(t, `{"kept":1,"request_id":"req-7"}`, string(params[0].Metadata))

	job := &rivertype.JobRow{Kind: "test", ID: 5, Metadata: params[0].Metadata}
	require.NoError(t, m.Work(t.Context(), job, func(ctx context.Context) error {
		logger.From(ctx).Info("doing work")
		require.Equal(t, "req-7", chimw.GetReqID(ctx), "carried on to calls the job makes")
		return nil
	}))
	for _, raw := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var line map[string]any
		require.NoError(t, json.Unmarshal(raw, &line))
		require.Equal(t, "req-7", line["request_id"], string(raw))
		require.Equal(t, "test", line["type"])
	}
}

func TestJobContext_KeepsTheErrorAndLogsAFailure(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	m := &jobContext{log: jsonLog(&logs)}
	sentinel := errors.New("handler failed")
	job := &rivertype.JobRow{}

	err := m.Work(t.Context(), job, func(context.Context) error { return sentinel })
	require.ErrorIs(t, err, sentinel)
	require.Panics(t, func() {
		_ = m.Work(t.Context(), job, func(context.Context) error { panic("boom") })
	}, "River recovers the panic, not the middleware")
	require.Equal(t, 2, bytes.Count(logs.Bytes(), []byte(`"level":"ERROR","msg":"job_finished"`)))
}

func TestErrorHandler_LogsAtError(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	h := &errorHandler{log: jsonLog(&logs)}
	job := &rivertype.JobRow{Metadata: []byte(`{"request_id":"req-9"}`)}

	require.Nil(t, h.HandleError(t.Context(), job, errors.New("job blew up")))
	require.Nil(t, h.HandlePanic(t.Context(), job, "boom", "stack"))
	for _, want := range []string{"job_failed", "job blew up", "job_panic", "boom", "req-9"} {
		require.Contains(t, logs.String(), want)
	}
}

func TestAlignedSchedule_IsWallClock(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 1, 10, 17, 30, 0, time.UTC)
	require.Equal(t, time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), alignedSchedule(time.Hour).Next(at))
}

// Upgrading River can add a table change. It reaches the database only through a
// goose migration, and nothing at run time would say that one is missing.
func TestRiverMigrationsAreUpToDate(t *testing.T) {
	t.Parallel()
	migrator, err := rivermigrate.New(riverpgxv5.New(nil), nil)
	require.NoError(t, err)
	all := migrator.AllVersions()

	files, err := fs.Glob(rootdb.Migrations, "migrations/*_river_v*.sql")
	require.NoError(t, err)
	latest := 0
	for _, file := range files {
		v, err := strconv.Atoi(regexp.MustCompile(`_river_v(\d+)\.sql$`).FindStringSubmatch(file)[1])
		require.NoError(t, err)
		latest = max(latest, v)
	}
	require.Equal(t, all[len(all)-1].Version, latest,
		"River has a newer schema: run 'task migration:river' (see .agents/ARCHITECTURE.md)")
}
