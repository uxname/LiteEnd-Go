package queue

// Scheduled jobs, and the one the template has. To add another, copy the three
// blocks below (args, worker, and a line in New); the rules are in
// .agents/ARCHITECTURE.md, "Background jobs".

import (
	"context"
	"fmt"
	"time"

	"github.com/riverqueue/river"

	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/logger"
)

// ProfileStatsArgs is the scheduled job that reports how many profiles exist.
type ProfileStatsArgs struct{}

// Kind names the job in the river_job table.
func (ProfileStatsArgs) Kind() string { return "profile_stats" }

type profileStatsWorker struct {
	river.WorkerDefaults[ProfileStatsArgs]
	queries *sqlc.Queries
}

func (w *profileStatsWorker) Work(ctx context.Context, _ *river.Job[ProfileStatsArgs]) error {
	count, err := w.queries.CountProfiles(ctx)
	if err != nil {
		return fmt.Errorf("count profiles: %w", err)
	}
	logger.From(ctx).Info("profile stats", "profiles", count)
	return nil
}

// scheduled enqueues args once per slot of length every, however many copies of
// the app run: only the elected leader enqueues, and the per-slot unique key
// covers a change of leader. A slot that passes while no copy is up is skipped.
func scheduled(every time.Duration, args river.JobArgs) *river.PeriodicJob {
	return river.NewPeriodicJob(alignedSchedule(every), func() (river.JobArgs, *river.InsertOpts) {
		return args, &river.InsertOpts{UniqueOpts: river.UniqueOpts{ByPeriod: every}}
	}, nil)
}

// alignedSchedule fires on multiples of its period counted in UTC: an hourly
// job on the hour, a daily one at 00:00 UTC. River keeps the schedule in the
// leader's memory, so river.PeriodicInterval would restart the countdown at
// every deploy, and an hourly job might never run.
type alignedSchedule time.Duration

// Next returns the first multiple of the period after t.
func (s alignedSchedule) Next(t time.Time) time.Time {
	return t.Truncate(time.Duration(s)).Add(time.Duration(s))
}
