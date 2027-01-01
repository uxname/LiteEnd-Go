package queue

// The example of "store data and enqueue its job in one transaction": a new
// profile and its welcome job exist together or not at all.

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/logger"
)

// WelcomeArgs is the job run once for a new profile.
type WelcomeArgs struct {
	ProfileID int32 `json:"profile_id"`
}

// Kind names the job in the river_job table.
func (WelcomeArgs) Kind() string { return "welcome" }

// InsertOpts keeps two racing first requests down to one job.
func (WelcomeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// ProfileStore is the sqlc queries with one change: CreateProfile also enqueues
// the welcome job.
type ProfileStore struct {
	*sqlc.Queries
	queue *Queue
}

// ProfileStore returns the queries the profile service is built on.
func (q *Queue) ProfileStore() ProfileStore { return ProfileStore{Queries: q.api.Queries, queue: q} }

// CreateProfile runs CreateProfileTx in a transaction of its own.
func (s ProfileStore) CreateProfile(ctx context.Context, sub string) (sqlc.Profile, error) {
	var p sqlc.Profile
	err := s.queue.api.InTx(ctx, func(ctx context.Context, tx pgx.Tx, q *sqlc.Queries) (err error) {
		p, err = s.CreateProfileTx(ctx, tx, q, sub)
		return err
	})
	if err != nil {
		return sqlc.Profile{}, fmt.Errorf("create profile with welcome job: %w", err)
	}
	return p, nil
}

// CreateProfileTx writes the profile through q and its job through tx, the
// transaction q runs in; the caller commits.
func (s ProfileStore) CreateProfileTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, sub string,
) (sqlc.Profile, error) {
	p, err := q.CreateProfile(ctx, sub)
	if err != nil {
		return sqlc.Profile{}, fmt.Errorf("insert profile: %w", err)
	}
	if _, err := s.queue.client.InsertTx(ctx, tx, WelcomeArgs{ProfileID: p.ID}, nil); err != nil {
		return sqlc.Profile{}, fmt.Errorf("enqueue welcome job: %w", err)
	}
	return p, nil
}

type welcomeWorker struct {
	river.WorkerDefaults[WelcomeArgs]
}

// Work stands for the e-mail a real product would send.
func (*welcomeWorker) Work(ctx context.Context, job *river.Job[WelcomeArgs]) error {
	logger.From(ctx).Info("welcome new profile", "profileId", job.Args.ProfileID)
	return nil
}
