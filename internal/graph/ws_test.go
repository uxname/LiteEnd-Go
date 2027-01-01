package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/graph/resolver"
	"github.com/uxname/liteend-go/internal/logger"
	"github.com/uxname/liteend-go/internal/profile"
)

// mockProfiles resolves every mock-auth caller to one dummy USER profile, so
// WebSocket tests can open an authenticated connection without OIDC.
type mockProfiles struct{}

func (mockProfiles) FindOrCreateBySub(_ context.Context, sub string) (sqlc.Profile, error) {
	return sqlc.Profile{ID: 7, OidcSub: sub, Roles: []sqlc.ProfileRole{sqlc.ProfileRoleUSER}}, nil
}

func (mockProfiles) FindBySub(context.Context, string) (*sqlc.Profile, error) {
	return nil, context.Canceled
}

func (mockProfiles) FindOrCreateMockUser(context.Context) (sqlc.Profile, error) {
	return sqlc.Profile{ID: 7, OidcSub: "mock", Roles: []sqlc.ProfileRole{sqlc.ProfileRoleUSER}}, nil
}

// syncBuffer is a goroutine-safe log sink: gqlgen logs from its own goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if err != nil {
		return n, fmt.Errorf("buffer log line: %w", err)
	}
	return n, nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// wsTestServer serves h with a request-scoped JSON logger writing to the
// returned buffer, mirroring how ContextLogger feeds logger.From in production.
func wsTestServer(t *testing.T, h http.Handler) (wsURL string, logs *syncBuffer) {
	t.Helper()
	logs = &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(logger.Into(r.Context(), log)))
	}))
	t.Cleanup(srv.Close)
	return strings.Replace(srv.URL, "http", "ws", 1) + "/graphql", logs
}

// mockHandler is NewHandler in mock-auth mode, so connection_init authenticates.
func mockHandler(r *resolver.Resolver) http.Handler {
	return NewHandler(r, auth.NewMiddleware(nil, mockProfiles{}, true), nil, true, nil)
}

type wsFrame struct {
	ID      string          `json:"id,omitempty"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// wsDial opens a graphql-transport-ws connection and sends connection_init
// with the given payload.
func wsDial(t *testing.T, url string, initPayload map[string]any) *coderws.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := coderws.Dial(ctx, url, &coderws.DialOptions{Subprotocols: []string{"graphql-transport-ws"}})
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	raw, err := json.Marshal(initPayload)
	require.NoError(t, err)
	require.NoError(t, wsjson.Write(ctx, conn, wsFrame{Type: "connection_init", Payload: raw}))
	return conn
}

// wsRead reads the next frame, failing the test after timeout.
func wsRead(t *testing.T, conn *coderws.Conn, timeout time.Duration) (wsFrame, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var f wsFrame
	if err := wsjson.Read(ctx, conn, &f); err != nil {
		return f, fmt.Errorf("read frame: %w", err)
	}
	return f, nil
}

// wsRun sends one operation and collects its frames up to and including complete.
func wsRun(t *testing.T, conn *coderws.Conn, id, query string) []wsFrame {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"query": query})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, wsjson.Write(ctx, conn, wsFrame{ID: id, Type: "subscribe", Payload: raw}))
	var frames []wsFrame
	for {
		f, err := wsRead(t, conn, 5*time.Second)
		require.NoError(t, err)
		if f.Type == "ping" || f.Type == "ka" {
			continue
		}
		frames = append(frames, f)
		if f.ID == id && f.Type == "complete" {
			return frames
		}
	}
}

// wsAck reads frames until connection_ack.
func wsAck(t *testing.T, conn *coderws.Conn) {
	t.Helper()
	for {
		f, err := wsRead(t, conn, 5*time.Second)
		require.NoError(t, err)
		if f.Type == "connection_ack" {
			return
		}
	}
}

func frameTypes(frames []wsFrame) []string {
	out := make([]string, 0, len(frames))
	for _, f := range frames {
		out = append(out, f.Type)
	}
	return out
}

// gqlgen's WebSocket transport pulls the response handler until it returns nil
// (end of stream); the logging extension must pass that nil through instead of
// dereferencing it, or every WebSocket operation logs a recovered panic and
// sends the client a spurious error frame after its data.
func TestWebsocket_OperationCompletesWithoutPanic(t *testing.T) {
	t.Parallel()
	url, logs := wsTestServer(t, mockHandler(&resolver.Resolver{}))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)

	frames := wsRun(t, conn, "1", "{ __typename }")

	require.Equal(t, []string{"next", "complete"}, frameTypes(frames))
	require.NotContains(t, logs.String(), "graphql_panic")
}

// expiringAuth authenticates every socket as one USER whose token expires at exp.
type expiringAuth struct{ exp time.Time }

func (a expiringAuth) AuthenticateCreds(context.Context, string, string) (*sqlc.Profile, time.Time, error) {
	return &sqlc.Profile{ID: 7, Roles: []sqlc.ProfileRole{sqlc.ProfileRoleUSER}}, a.exp, nil
}

// wsCloseStatus waits for the server to close conn and returns the close code.
func wsCloseStatus(t *testing.T, conn *coderws.Conn, within time.Duration) coderws.StatusCode {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		_, err := wsRead(t, conn, time.Until(deadline))
		if err != nil {
			return coderws.CloseStatus(err)
		}
	}
	t.Fatalf("socket still open after %s", within)
	return -1
}

// wsCloseError reads until the server closes conn and returns code and reason.
func wsCloseError(t *testing.T, conn *coderws.Conn) coderws.CloseError {
	t.Helper()
	for {
		if _, err := wsRead(t, conn, 5*time.Second); err != nil {
			var closed coderws.CloseError
			require.ErrorAs(t, err, &closed)
			return closed
		}
	}
}

// The acknowledgement carries nothing: echoing connection_init sent the token back.
func TestWebsocket_AckDoesNotEchoTheToken(t *testing.T) {
	t.Parallel()
	url, _ := wsTestServer(t, mockHandler(&resolver.Resolver{}))
	conn := wsDial(t, url, map[string]any{"Authorization": "Bearer abc"})

	ack, err := wsRead(t, conn, 5*time.Second)
	require.NoError(t, err)
	require.Equal(t, "connection_ack", ack.Type)
	require.Empty(t, string(ack.Payload))
}

// An anonymous socket is only ever a held resource (every WS operation needs a
// user), so connection_init without valid credentials must close it with 4403.
func TestWebsocket_AnonymousInitRejected(t *testing.T) {
	t.Parallel()
	url, _ := wsTestServer(t, NewHandler(&resolver.Resolver{}, auth.NewMiddleware(nil, nil, false), nil, true, nil))
	conn := wsDial(t, url, map[string]any{})

	require.Equal(t, coderws.StatusCode(wsCloseUnauthorized), wsCloseStatus(t, conn, 5*time.Second))
}

// outageAuth accepts the first ok sockets/operations, then cannot check any more.
type outageAuth struct{ ok atomic.Int32 }

func (a *outageAuth) AuthenticateCreds(context.Context, string, string) (*sqlc.Profile, time.Time, error) {
	if a.ok.Add(-1) < 0 {
		return nil, time.Time{}, auth.ErrUnavailable
	}
	return &sqlc.Profile{ID: 7, Roles: []sqlc.ProfileRole{sqlc.ProfileRoleUSER}}, time.Time{}, nil
}

// An outage is not a refusal: a client told "unauthorized" signs its user out.
func TestWebsocket_AuthOutageIsNotUnauthorized(t *testing.T) {
	t.Parallel()
	url, _ := wsTestServer(t, newHandler(&resolver.Resolver{}, &outageAuth{}, nil, true, nil, testLimits))
	require.Equal(t, coderws.StatusTryAgainLater, wsCloseStatus(t, wsDial(t, url, map[string]any{}), 5*time.Second))

	once := &outageAuth{}
	once.ok.Store(1)
	url, _ = wsTestServer(t, newHandler(&resolver.Resolver{}, once, nil, true, nil, testLimits))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)
	refused := string(wsRun(t, conn, "1", "{ __typename }")[0].Payload)
	require.Contains(t, refused, `"SERVICE_UNAVAILABLE"`)
	require.Contains(t, refused, "requestId")
}

// Net/http drops its deadlines on hijack, so a socket that never sends
// connection_init must be closed by the transport's own timeout.
func TestWebsocket_SilentSocketClosedAfterInitTimeout(t *testing.T) {
	t.Parallel()
	h := newHandler(&resolver.Resolver{}, expiringAuth{}, nil, true, nil,
		wsLimits{initTimeout: 200 * time.Millisecond, pingPong: time.Hour, maxPerUser: config.WSMaxConnsPerUser})
	url, _ := wsTestServer(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := coderws.Dial(ctx, url, &coderws.DialOptions{Subprotocols: []string{"graphql-transport-ws"}})
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	require.Equal(t, coderws.StatusProtocolError, wsCloseStatus(t, conn, 3*time.Second))
}

// An initialised graphql-transport-ws socket that stops answering pings is
// reaped instead of being held forever.
func TestWebsocket_IdleSocketWithoutPongClosed(t *testing.T) {
	t.Parallel()
	h := newHandler(&resolver.Resolver{}, expiringAuth{}, nil, true, nil,
		wsLimits{initTimeout: time.Second, pingPong: 100 * time.Millisecond, maxPerUser: config.WSMaxConnsPerUser})
	url, _ := wsTestServer(t, h)
	conn := wsDial(t, url, map[string]any{})

	_ = wsCloseStatus(t, conn, 3*time.Second) // never answers ping → must close
}

// A socket must not outlive the bearer token that authenticated it.
func TestWebsocket_SocketClosedWhenTokenExpires(t *testing.T) {
	t.Parallel()
	h := newHandler(&resolver.Resolver{}, expiringAuth{exp: time.Now().Add(300 * time.Millisecond)}, nil, true, nil,
		wsLimits{initTimeout: time.Second, pingPong: time.Hour, maxPerUser: config.WSMaxConnsPerUser})
	url, _ := wsTestServer(t, h)
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)

	_ = wsCloseStatus(t, conn, 3*time.Second)
}

// One user may hold maxPerUser sockets on a replica: the next is refused with
// "try again later", and closing one frees its slot.
func TestWebsocket_OpenSocketsCappedPerUser(t *testing.T) {
	t.Parallel()
	h := newHandler(&resolver.Resolver{}, expiringAuth{}, nil, true, nil,
		wsLimits{initTimeout: time.Second, pingPong: time.Hour, maxPerUser: 2})
	url, _ := wsTestServer(t, h)
	first := wsDial(t, url, map[string]any{})
	wsAck(t, first)
	second := wsDial(t, url, map[string]any{})
	wsAck(t, second)

	require.Equal(t, coderws.StatusTryAgainLater, wsCloseStatus(t, wsDial(t, url, map[string]any{}), 5*time.Second))

	require.NoError(t, first.Close(coderws.StatusNormalClosure, ""))
	// The server frees the slot when it sees the close, so retry.
	require.Eventually(t, func() bool {
		conn := wsDial(t, url, map[string]any{})
		f, err := wsRead(t, conn, 2*time.Second)
		return err == nil && f.Type == "connection_ack"
	}, 4*time.Second, 100*time.Millisecond)
}

// countingLimiter allows the first budget events and records every key charged.
type countingLimiter struct {
	mu     sync.Mutex
	budget int
	keys   []string
}

func (l *countingLimiter) Allow(_ context.Context, key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keys = append(l.keys, key)
	return len(l.keys) <= l.budget, time.Second
}

func (l *countingLimiter) charged() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.keys...)
}

var testLimits = wsLimits{initTimeout: time.Second, pingPong: time.Hour, maxPerUser: config.WSMaxConnsPerUser}

// The HTTP rate limiter sees only the upgrade request, so every operation sent
// over the socket must be charged to the same per-IP budget by the handler.
func TestWebsocket_OperationsDrawFromTheHTTPRateBudget(t *testing.T) {
	t.Parallel()
	lim := &countingLimiter{budget: 2}
	url, _ := wsTestServer(t, newHandler(&resolver.Resolver{}, expiringAuth{}, lim, true, nil, testLimits))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)

	require.Equal(t, []string{"next", "complete"}, frameTypes(wsRun(t, conn, "1", "{ __typename }")))
	require.Equal(t, []string{"next", "complete"}, frameTypes(wsRun(t, conn, "2", "{ __typename }")))
	over := wsRun(t, conn, "3", "{ __typename }")

	require.Contains(t, string(over[0].Payload), `"TOO_MANY_REQUESTS"`)
	require.Equal(t, []string{"rl:auth:127.0.0.1", "rl:auth:127.0.0.1", "rl:auth:127.0.0.1"}, lim.charged())
}

// HTTP operations are already charged by the RateLimit middleware; the handler
// must not charge them a second time.
func TestHTTP_OperationIsNotChargedTwice(t *testing.T) {
	t.Parallel()
	lim := &countingLimiter{budget: 0}
	h := newHandler(&resolver.Resolver{}, expiringAuth{}, lim, true, nil, testLimits)
	req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ __typename }"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), "TOO_MANY_REQUESTS")
	require.Empty(t, lim.charged())
}

// One socket may hold at most WSMaxSubscriptionsPerConn live subscriptions, and
// ending one frees its slot.
func TestWebsocket_SubscriptionsCappedPerConnection(t *testing.T) {
	t.Parallel()
	res := &resolver.Resolver{PubSub: profile.NewPubSub(nil, slog.New(slog.DiscardHandler)), Log: slog.New(slog.DiscardHandler)}
	url, _ := wsTestServer(t, mockHandler(res))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := json.Marshal(map[string]any{"query": "subscription { profileUpdated { id } }"})
	require.NoError(t, err)
	subscribe := func(id string) {
		require.NoError(t, wsjson.Write(ctx, conn, wsFrame{ID: id, Type: "subscribe", Payload: raw}))
	}
	refusal := func(within time.Duration) string {
		for {
			f, err := wsRead(t, conn, within)
			if err != nil {
				return ""
			}
			if f.Type == "error" || (f.Type == "next" && strings.Contains(string(f.Payload), "errors")) {
				return string(f.Payload)
			}
		}
	}

	for i := range config.WSMaxSubscriptionsPerConn + 1 {
		subscribe(strconv.Itoa(i))
	}
	require.Contains(t, refusal(5*time.Second), "TOO_MANY_SUBSCRIPTIONS")

	require.NoError(t, wsjson.Write(ctx, conn, wsFrame{ID: "0", Type: "complete"}))
	// The server frees the slot on the subscription's own goroutine, so retry: a
	// fixed pause was too short on a loaded machine. A refused attempt takes no
	// slot, and an accepted one stays silent.
	require.Eventually(t, func() bool {
		subscribe("again-" + strconv.FormatInt(time.Now().UnixNano(), 10))
		return refusal(300*time.Millisecond) == ""
	}, 4*time.Second, 50*time.Millisecond)
}

// A subscription only makes sense on a socket, which carries the cap; over plain
// HTTP it would hold a request open outside any subscription limit.
func TestHTTP_SubscriptionRefused(t *testing.T) {
	t.Parallel()
	url, logs := wsTestServer(t, mockHandler(&resolver.Resolver{}))
	resp, err := http.Post(strings.Replace(url, "ws", "http", 1), "application/json",
		strings.NewReader(`{"query":"subscription { profileUpdated { id } }"}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	require.Contains(t, string(body), "SUBSCRIPTIONS_REQUIRE_WEBSOCKET")
	require.Contains(t, string(body), "requestId")
	require.Equal(t, 1, strings.Count(logs.String(), "graphql_error"))
}

// An operation is charged before any parse or validation work: one rejected
// by the complexity limit (or a parse error) used to cost nothing.
func TestWebsocket_RejectedOperationsAreCharged(t *testing.T) {
	t.Parallel()
	lim := &countingLimiter{budget: 100}
	url, _ := wsTestServer(t, newHandler(&resolver.Resolver{}, expiringAuth{}, lim, true, nil, testLimits))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)

	_ = wsRun(t, conn, "1", "{ "+strings.Repeat("__typename ", 300)+"}") // over complexity
	_ = wsRun(t, conn, "2", "{ not valid")                               // parse error

	require.Len(t, lim.charged(), 2)
}

// mutableAuth resolves every socket to profile 7 with whatever roles are
// current, like the real profile lookup after a role change.
type mutableAuth struct {
	mu    sync.Mutex
	roles []sqlc.ProfileRole
}

func (a *mutableAuth) AuthenticateCreds(context.Context, string, string) (*sqlc.Profile, time.Time, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return &sqlc.Profile{ID: 7, Roles: append([]sqlc.ProfileRole(nil), a.roles...)}, time.Time{}, nil
}

func (a *mutableAuth) set(roles ...sqlc.ProfileRole) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.roles = roles
}

// A role revoked while a socket is open must stop working on that socket too:
// the profile used to be resolved once, at connection_init, for the socket's
// whole life.
func TestWebsocket_RevokedRoleStopsWorkingOnAnOpenSocket(t *testing.T) {
	t.Parallel()
	a := &mutableAuth{roles: []sqlc.ProfileRole{sqlc.ProfileRoleUSER, sqlc.ProfileRoleADMIN}}
	url, _ := wsTestServer(t, newHandler(&resolver.Resolver{}, a, nil, true, nil, testLimits))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)

	before := wsRun(t, conn, "1", `{ echo(text: "hi") }`)
	a.set(sqlc.ProfileRoleUSER)
	after := wsRun(t, conn, "2", `{ echo(text: "hi") }`)

	require.Contains(t, string(before[0].Payload), `"echo":"hi"`)
	require.Contains(t, string(after[0].Payload), `"FORBIDDEN"`)
}

// blockableAuth accepts its user until block is set, like the operator's UPDATE.
type blockableAuth struct{ block atomic.Bool }

func (a *blockableAuth) AuthenticateCreds(context.Context, string, string) (*sqlc.Profile, time.Time, error) {
	if a.block.Load() {
		return nil, time.Time{}, auth.ErrBlocked
	}
	return &sqlc.Profile{ID: 7}, time.Time{}, nil
}

// An open socket, and so every subscription on it, ends once its user is
// blocked; a new one is refused with the ACCOUNT_BLOCKED reason.
func TestWebsocket_BlockedUserIsDisconnected(t *testing.T) {
	t.Parallel()
	a := &blockableAuth{}
	limits := testLimits
	limits.blockCheck = 20 * time.Millisecond
	url, _ := wsTestServer(t, newHandler(&resolver.Resolver{}, a, nil, true, nil, limits))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)

	a.block.Store(true)
	require.Equal(t, coderws.CloseError{Code: wsCloseUnauthorized, Reason: wsReasonBlocked}, wsCloseError(t, conn))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	refused := wsDial(t, url, map[string]any{})
	var closed coderws.CloseError
	for {
		if _, _, err := refused.Read(ctx); err != nil {
			require.ErrorAs(t, err, &closed)
			break
		}
	}
	require.Equal(t, coderws.StatusCode(wsCloseUnauthorized), closed.Code)
	require.Equal(t, "ACCOUNT_BLOCKED", closed.Reason)
}
