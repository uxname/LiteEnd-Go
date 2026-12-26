package db

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// frozenPostgres completes the handshake and then never answers a query, like a
// server that stopped with its connections open. It returns its address.
func frozenPostgres(t *testing.T) string {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go serveFrozen(conn)
		}
	}()
	return l.Addr().String()
}

func serveFrozen(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	backend := pgproto3.NewBackend(conn, conn)
	msg, err := backend.ReceiveStartupMessage()
	if _, ok := msg.(*pgproto3.StartupMessage); err != nil || !ok {
		return // a cancel request is answered by closing
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if backend.Flush() != nil {
		return
	}
	// Swallow everything until the client gives the connection up.
	for {
		msg, err := backend.Receive()
		if _, done := msg.(*pgproto3.Terminate); done || err != nil {
			return
		}
	}
}

func TestBoundedDB_FrozenPostgresDoesNotHoldTheCaller(t *testing.T) {
	t.Parallel()
	pool, err := pgxpool.New(context.Background(), "postgres://u@"+frozenPostgres(t)+"/d?sslmode=disable")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	db := boundedDB{db: pool, timeout: 200 * time.Millisecond}

	calls := map[string]func(context.Context) error{
		"exec": func(ctx context.Context) error {
			_, err := db.Exec(ctx, "SELECT 1")
			return err
		},
		"query": func(ctx context.Context) error {
			rows, err := db.Query(ctx, "SELECT 1")
			if err != nil {
				return err
			}
			defer rows.Close()
			rows.Next()
			return rows.Err()
		},
		"query row": func(ctx context.Context) error { return db.QueryRow(ctx, "SELECT 1").Scan(new(int)) },
	}
	for name, call := range calls {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		require.ErrorIs(t, call(ctx), context.DeadlineExceeded, name)
		require.NoError(t, ctx.Err(), "%s: the caller's own deadline ended the wait", name)
		cancel()
	}
}
