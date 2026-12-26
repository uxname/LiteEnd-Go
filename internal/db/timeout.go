package db

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/uxname/liteend-go/internal/db/sqlc"
)

// boundedDB gives every query a client-side deadline, so a server that stops
// answering cannot hold a request for as long as the caller is willing to wait.
//
// shortcut: one bound for every caller of Queries; a job that needs a longer
// statement builds its own sqlc.New(database.Pool), still under statement_timeout.
// Transactions are not covered either: Queries.WithTx binds to the raw tx, so a
// caller that opens one must pass a context with a deadline.
type boundedDB struct {
	db      sqlc.DBTX
	timeout time.Duration
}

func (b boundedDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.db.Exec(ctx, sql, args...)
}

func (b boundedDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	rows, err := b.db.Query(ctx, sql, args...)
	if err != nil {
		cancel()
		return nil, err
	}
	return boundedRows{Rows: rows, cancel: cancel}, nil
}

func (b boundedDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	return boundedRow{row: b.db.QueryRow(ctx, sql, args...), cancel: cancel}
}

type boundedRows struct {
	pgx.Rows

	cancel context.CancelFunc
}

func (r boundedRows) Close() {
	r.Rows.Close()
	r.cancel()
}

type boundedRow struct {
	row    pgx.Row
	cancel context.CancelFunc
}

func (r boundedRow) Scan(dest ...any) error {
	defer r.cancel()
	return r.row.Scan(dest...) //nolint:wrapcheck // callers match pgx.ErrNoRows
}
