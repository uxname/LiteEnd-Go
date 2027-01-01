// Package queue provides background jobs over River: job rows live in Postgres,
// so a job can be enqueued in the same transaction as the data it belongs to.
package queue

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/uxname/liteend-go/internal/db"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/logger"
)

const (
	// concurrency is how many jobs one copy of the app runs at once.
	concurrency = 5
	// fetchCooldown is the pause between two fetches. A fetch takes only as many
	// jobs as there are free workers, so River's default of 100 ms caps one copy
	// at concurrency x 10 short jobs a second.
	fetchCooldown = 5 * time.Millisecond
	// jobTimeout cancels a job's context. A job that needs longer says so with
	// its worker's Timeout method; do not raise this for it.
	jobTimeout = time.Minute
	// RescueAfter is when a job still marked running is taken as lost with its
	// process (River has no heartbeat) and retried. A worker with a longer
	// Timeout is left alone until that much has passed, so a lost long job waits
	// that long. The leader looks every 30 s.
	RescueAfter = jobTimeout + 30*time.Second
	// softStopTimeout is what a running job gets on shutdown before its context is
	// cancelled; a job stopped that way runs again and loses no attempt.
	softStopTimeout = 8 * time.Second
	// completedRetention keeps finished jobs, and with them their dedup keys. The
	// cleaner runs every 30 s, so a duplicate is refused for 60-90 s.
	completedRetention = 60 * time.Second
	// failedRetention keeps jobs that ran out of attempts for inspection.
	failedRetention = 90 * 24 * time.Hour
	// testJobAttempts is the first run plus three retries.
	testJobAttempts = 4
)

// TestJobArgs is the demo job. Fields tagged river:"unique" make up its dedup
// key, so the same message from the same user is queued once.
type TestJobArgs struct {
	UserID  int32  `json:"user_id" river:"unique"`
	Message string `json:"message" river:"unique"`
	Date    string `json:"date"`
}

// Kind names the job in the river_job table.
func (TestJobArgs) Kind() string { return "test" }

// InsertOpts applies to every insert of this job.
func (TestJobArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: testJobAttempts,
		// The default states leave out discarded and cancelled, so a job that
		// failed for good can be enqueued again at once.
		UniqueOpts: river.UniqueOpts{ByArgs: true},
	}
}

// Queue enqueues background jobs and runs them.
type Queue struct {
	client *river.Client[pgx.Tx]
	api    *db.DB
	log    *slog.Logger
}

// New builds the queue. Nothing runs until Start. Enqueueing writes through api,
// the pool of the requests; the workers, and River itself, use only own, so that
// a busy queue cannot take the connections requests need. statsEvery is the
// period of the profile statistics job.
func New(api, own *db.DB, log *slog.Logger, statsEvery time.Duration) (*Queue, error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, &testWorker{})
	river.AddWorker(workers, &welcomeWorker{})
	river.AddWorker(workers, &profileStatsWorker{queries: own.Queries})

	client, err := river.NewClient(riverpgxv5.New(own.Pool), &river.Config{
		Queues:                      map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: concurrency}},
		FetchCooldown:               fetchCooldown,
		Workers:                     workers,
		Logger:                      log,
		Middleware:                  []rivertype.Middleware{&jobContext{log: log}},
		ErrorHandler:                &errorHandler{log: log},
		PeriodicJobs:                []*river.PeriodicJob{scheduled(statsEvery, ProfileStatsArgs{})},
		JobTimeout:                  jobTimeout,
		RescueStuckJobsAfter:        RescueAfter,
		SoftStopTimeout:             softStopTimeout,
		CompletedJobRetentionPeriod: completedRetention,
		DiscardedJobRetentionPeriod: failedRetention,
	})
	if err != nil {
		return nil, fmt.Errorf("build queue client: %w", err)
	}
	return &Queue{client: client, api: api, log: log}, nil
}

// Start runs the workers in the background. Cancelling ctx does not stop them:
// Stop does, after the HTTP server has drained.
func (q *Queue) Start(ctx context.Context) error {
	if err := q.client.Start(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("start queue worker: %w", err)
	}
	return nil
}

// Stop waits for running jobs, cancelling them after softStopTimeout. A handler
// that ignores the cancel is abandoned a few seconds later.
func (q *Queue) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), softStopTimeout+5*time.Second)
	defer cancel()
	if err := q.client.Stop(ctx); err != nil {
		q.log.Warn("queue did not stop in time", "error", err)
	}
}

// AddTestJob enqueues a test job for userID, deduplicated per user and message.
func (q *Queue) AddTestJob(ctx context.Context, userID int32, message string) error {
	var res *rivertype.JobInsertResult
	err := q.api.InTx(ctx, func(ctx context.Context, tx pgx.Tx, _ *sqlc.Queries) (err error) {
		res, err = q.client.InsertTx(ctx, tx, TestJobArgs{
			UserID:  userID,
			Message: message,
			Date:    time.Now().UTC().Format(time.RFC3339),
		}, nil)
		if err != nil {
			return fmt.Errorf("insert job: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("enqueue test job: %w", err)
	}
	if res.UniqueSkippedAsDuplicate {
		logger.From(ctx).Debug("test job deduplicated", "job_id", res.Job.ID)
	}
	return nil
}

type testWorker struct {
	river.WorkerDefaults[TestJobArgs]
}

// NextRetry waits roughly 15-45 s, then 16-75 s, then 31-120 s.
func (*testWorker) NextRetry(job *river.Job[TestJobArgs]) time.Time {
	n := job.Attempt - 1
	secs := n*n*n*n + 15 + rand.IntN(30)*(n+1) //nolint:gosec // retry jitter, not security-sensitive
	return time.Now().Add(time.Duration(secs) * time.Second)
}

func (*testWorker) Work(ctx context.Context, job *river.Job[TestJobArgs]) error {
	// The message is user text: log its size, never its content (mutation
	// variables are kept out of the GraphQL log for the same reason).
	log := logger.From(ctx)
	log.Info("processing test job", "message_len", len(job.Args.Message), "date", job.Args.Date)
	select { // simulated work; the job's deadline or a shutdown ends it early
	case <-time.After(time.Second):
	case <-ctx.Done():
		return fmt.Errorf("test job interrupted: %w", ctx.Err())
	}
	log.Info("finished test job", "message_len", len(job.Args.Message))
	return nil
}
