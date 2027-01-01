package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
)

// InTx runs fn in one transaction, committed when fn returns nil. The whole of it
// has the deadline of one query (boundedDB does not cover transactions). fn gets
// the transaction itself too, for what is not a query of ours: enqueueing a job.
func (d *DB) InTx(ctx context.Context, fn func(context.Context, pgx.Tx, *sqlc.Queries) error) error {
	ctx, cancel := context.WithTimeout(ctx, config.DBQueryTimeout)
	defer cancel()
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error { return fn(ctx, tx, sqlc.New(tx)) })
	if err != nil {
		return fmt.Errorf("transaction: %w", err)
	}
	return nil
}
