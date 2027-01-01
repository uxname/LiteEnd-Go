// Package graph wires the gqlgen server: transports, WebSocket auth, error
// presenter, logging, and the GraphQL playground.
package graph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/lru"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/99designs/gqlgen/graphql/playground"
	coderws "github.com/coder/websocket"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/graph/generated"
	"github.com/uxname/liteend-go/internal/graph/resolver"
	"github.com/uxname/liteend-go/internal/logger"
	"github.com/uxname/liteend-go/internal/middleware"
	appredis "github.com/uxname/liteend-go/internal/redis"
)

// wsCloseUnauthorized closes a WebSocket whose connection_init carried no
// valid credentials (4403 mirrors HTTP 403, as graphql-ws clients expect).
const wsCloseUnauthorized = 4403

// wsCloseTryAgain closes one whose credentials could not be checked (the RFC
// 6455 registry's "try again later"): graphql-ws clients reconnect after it.
const wsCloseTryAgain = 1013

// wsReasonBlocked is the close reason of a socket refused for a blocked account.
const wsReasonBlocked = "ACCOUNT_BLOCKED"

var (
	errUnauthorizedSocket = errors.New("unauthorized")
	errTooManySockets     = errors.New("too many open connections")
)

// credsAuthenticator is the slice of auth.Middleware the WebSocket init needs.
type credsAuthenticator interface {
	AuthenticateCreds(ctx context.Context, bearer, mockSub string) (*sqlc.Profile, time.Time, error)
}

// wsLimits bounds a WebSocket's lifetime. NewHandler uses the config values;
// tests shorten them.
type wsLimits struct {
	initTimeout time.Duration // connection_init must arrive within this
	pingPong    time.Duration // idle sockets that stop answering pings are closed
	tokenGrace  time.Duration // how long a socket may outlive its bearer token
	blockCheck  time.Duration // how often a socket's user is checked for a block; 0: never
	maxPerUser  int           // open sockets one user may hold on this replica
}

// wsConns counts a replica's open sockets per user: every socket holds a goroutine,
// pings and a block check, and the HTTP rate limit only meters new connections.
type wsConns struct {
	mu sync.Mutex
	n  map[int32]int
}

// acquire takes one of the user's socket slots; false when all are taken.
func (c *wsConns) acquire(userID int32, limit int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[userID] >= limit {
		return false
	}
	c.n[userID]++
	return true
}

func (c *wsConns) release(userID int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[userID]--; c.n[userID] <= 0 {
		delete(c.n, userID)
	}
}

// opLimiter charges one event to a rate budget (redis.Limiter).
type opLimiter interface {
	Allow(ctx context.Context, key string) (allowed bool, retryAfter time.Duration)
}

type (
	connCancelKey  struct{}
	connReleaseKey struct{}
	rateKeyKey     struct{}
	wsConnKey      struct{}
	wsCredsKey     struct{}
	// subscriptionSlotsKey carries a socket's chan struct{} of live subscriptions.
	subscriptionSlotsKey struct{}
	// wsSocketKey carries the request's *wsSocket.
	wsSocketKey struct{}
)

// wsSocket holds the connection a request was upgraded to: gqlgen closes a
// cancelled socket with 1000 "terminated" and offers no way to say why.
type wsSocket struct{ conn transport.WebsocketConn }

// capturingWebsocket is gqlgen's adapter, remembering the connection it accepts.
type capturingWebsocket struct {
	transport.CoderWebsocketImplementation
}

func (c capturingWebsocket) Accept(
	w http.ResponseWriter, r *http.Request, options transport.WebsocketAcceptOptions,
) (transport.WebsocketConn, error) {
	conn, err := c.CoderWebsocketImplementation.Accept(w, r, options)
	if socket, ok := r.Context().Value(wsSocketKey{}).(*wsSocket); ok && err == nil {
		socket.conn = conn
	}
	return conn, err //nolint:wrapcheck // gqlgen's own adapter, passed through
}

// wsCreds are the credentials a socket authenticated with, kept so every
// operation can re-resolve the user instead of trusting the init-time copy.
type wsCreds struct{ bearer, mockSub string }

// NewHandler builds the GraphQL HTTP handler (queries, mutations, subscriptions).
// isProd disables introspection and masks internal error messages in production.
// allowedOrigins is the HTTP CORS allowlist, reused to authorize cross-origin
// WebSocket handshakes; empty means no cross-origin handshake is allowed, in
// every environment. limiter is the per-IP HTTP budget (nil without Redis):
// operations sent over a WebSocket are charged to it here, since the HTTP
// middleware only ever sees the upgrade request.
func NewHandler(
	r *resolver.Resolver,
	mw *auth.Middleware,
	limiter *appredis.Limiter,
	isProd bool,
	allowedOrigins []string,
) http.Handler {
	var lim opLimiter
	if limiter != nil {
		lim = limiter
	}
	return newHandler(r, mw, lim, isProd, allowedOrigins, wsLimits{
		initTimeout: config.WSInitTimeout,
		pingPong:    config.WSPingPongInterval,
		tokenGrace:  config.OIDCClockSkew,
		blockCheck:  config.WSBlockCheckInterval,
		maxPerUser:  config.WSMaxConnsPerUser,
	})
}

func newHandler(
	r *resolver.Resolver,
	mw credsAuthenticator,
	limiter opLimiter,
	isProd bool,
	allowedOrigins []string,
	limits wsLimits,
) http.Handler {
	srv := handler.New(generated.NewExecutableSchema(generated.Config{Resolvers: r}))

	srv.AddTransport(transport.Options{})
	srv.AddTransport(transport.GET{})
	srv.AddTransport(transport.POST{})
	// No MultipartForm transport: the schema has no Upload scalar (files go
	// through REST /upload), and multipart only offered a CORS-simple way to
	// send a mutation from another site.

	// coder/websocket (gqlgen's default adapter since it dropped gorilla) only
	// authorizes same-origin handshakes, but the SPA lives on another origin — so
	// mirror the HTTP CORS allowlist. Patterns carrying a scheme are matched
	// against "scheme://host", which is exactly the CORS_ORIGIN format.
	// An empty list is never allow-all — the fail-fast on an empty CORS_ORIGIN
	// only fires for NODE_ENV=production, so a staging deployment used to accept
	// every origin. coder/websocket still lets same-origin and Origin-less
	// (non-browser) clients through, so only cross-origin browsers are refused.
	accept := coderws.AcceptOptions{OriginPatterns: allowedOrigins}
	conns := &wsConns{n: make(map[int32]int)}

	// WebSocket transport. gqlgen negotiates both the modern
	// "graphql-transport-ws" (graphql-ws lib) and legacy subprotocols, so the
	// SPA's graphql-ws client connects without changes.
	//
	// A socket is a long-lived resource the HTTP timeouts no longer cover once
	// the connection is hijacked, so it is bounded here instead: init must come
	// within initTimeout, an idle graphql-transport-ws socket that stops
	// answering pings is closed (KeepAlivePingInterval only serves the legacy
	// protocol), and every frame is capped.
	readLimit := int64(config.WSPayloadReadLimit)
	srv.AddTransport(&transport.Websocket{
		KeepAlivePingInterval: config.WSKeepAlivePingInterval,
		InitTimeout:           limits.initTimeout,
		PingPongInterval:      limits.pingPong,
		PayloadReadLimit:      &readLimit,
		Implementation: capturingWebsocket{
			transport.CoderWebsocketImplementation{AcceptOptions: accept},
		},
		InitFunc: initSocket(mw, limits, conns),
		CloseFunc: func(ctx context.Context, _ int) {
			if cancel, ok := ctx.Value(connCancelKey{}).(context.CancelFunc); ok {
				cancel()
			}
			if release, ok := ctx.Value(connReleaseKey{}).(func()); ok {
				release()
			}
		},
	})

	// A socket lives for up to its token's lifetime, and roles change in the
	// database meanwhile: each operation re-resolves the user (through the
	// profile cache) rather than running on the connection_init snapshot.
	present := newErrorPresenter(isProd)
	srv.AroundOperations(refreshWebsocketUser(mw, present))
	srv.AroundOperations(limitSubscriptions(present))
	// After the refresh above, so a socket is judged by its user as of now.
	srv.AroundFields(enforceAccess(fieldAccess))

	// Charged first, before any parse or validation work: an operation that is
	// then rejected (parse error, over a cap, over complexity) costs a unit too.
	if limiter != nil {
		srv.Use(wsOperationCharge{limiter: limiter})
	}

	// Bound the cost of a query before gqlgen spends anything on it: parsing and
	// validation run, and the validated document enters the query cache (keyed
	// by its full text), before FixedComplexityLimit ever sees the operation.
	// The byte cap also bounds what the caches can hold; the field cap — on a
	// cheap pre-parse — bounds validation, whose overlapping-fields rule is
	// quadratic in repeated selections (5000 tokens of them took ~1.7 s).
	srv.Use(queryShapeLimit{maxBytes: config.GraphQLMaxQueryBytes, maxFields: config.GraphQLMaxFields})
	srv.SetParserTokenLimit(config.GraphQLParserTokenLimit)
	// Suggestions ("Did you mean …") would enumerate the schema that disabled
	// introspection hides.
	srv.SetDisableSuggestion(isProd)
	srv.SetQueryCache(lru.New[*ast.QueryDocument](config.GraphQLQueryCacheSize))
	// Introspection is a useful dev affordance but leaks the full schema; disable
	// it in production.
	if !isProd {
		srv.Use(extension.Introspection{})
	}
	srv.Use(extension.AutomaticPersistedQuery{Cache: lru.New[string](config.GraphQLAPQCacheSize)})
	// Bound the cost of a single operation so deeply nested/expensive queries
	// cannot exhaust server resources.
	srv.Use(extension.FixedComplexityLimit(config.GraphQLComplexityLimit))
	srv.Use(&LoggingExtension{})

	// A panic inside a resolver is recovered by gqlgen, never by
	// middleware.Recoverer — so `panic_recovered` does not fire for the single
	// most likely place to panic. gqlgen's default writes the value and the
	// stack to stderr with fmt.Fprintln + debug.PrintStack: raw text, no
	// request_id, and a shape a JSON log collector drops. Route it through the
	// request-scoped logger instead; the user-facing message is unchanged.
	srv.SetRecoverFunc(recoverPanic)

	srv.SetErrorPresenter(present)

	// Remember the caller's rate key before a possible upgrade: RealIP has
	// already resolved the client address, and the socket's operations inherit
	// this request context.
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := context.WithValue(req.Context(), rateKeyKey{}, middleware.RateKey(req))
		req = req.WithContext(context.WithValue(ctx, wsSocketKey{}, &wsSocket{}))
		req.Body = oversizeStatus{ReadCloser: req.Body, w: w}
		srv.ServeHTTP(w, req)
	})
}

// initSocket authenticates connection_init and bounds how long the socket lives.
func initSocket(mw credsAuthenticator, limits wsLimits, conns *wsConns) transport.WebsocketInitFunc {
	return func(ctx context.Context, initPayload transport.InitPayload) (context.Context, *transport.InitPayload, error) {
		bearer := auth.StripBearer(initPayload.Authorization())
		mockSub := initPayload.GetString("x-mock-sub")
		user, expiresAt, err := mw.AuthenticateCreds(ctx, bearer, mockSub)
		if errors.Is(err, auth.ErrUnavailable) {
			ctx = transport.WithWebsocketCloseCode(ctx, wsCloseTryAgain)
			return transport.AppendCloseReason(ctx, err.Error()), nil, err
		}
		if errors.Is(err, auth.ErrBlocked) {
			ctx = transport.WithWebsocketCloseCode(ctx, wsCloseUnauthorized)
			return transport.AppendCloseReason(ctx, wsReasonBlocked), nil, err
		}
		if err != nil {
			// Every operation over a socket needs a user (the one subscription
			// requires auth; anonymous queries have HTTP), so an anonymous
			// socket is only ever a held resource. Refuse it at init.
			ctx = transport.WithWebsocketCloseCode(ctx, wsCloseUnauthorized)
			return transport.AppendCloseReason(ctx, "unauthorized"), nil, errUnauthorizedSocket
		}
		if !conns.acquire(user.ID, limits.maxPerUser) {
			ctx = transport.WithWebsocketCloseCode(ctx, wsCloseTryAgain)
			return transport.AppendCloseReason(ctx, errTooManySockets.Error()), nil, errTooManySockets
		}
		// CloseFunc frees the slot; once makes a repeated close harmless.
		var once sync.Once
		ctx = context.WithValue(ctx, connReleaseKey{}, func() { once.Do(func() { conns.release(user.ID) }) })
		ctx = context.WithValue(auth.WithUser(ctx, user), wsConnKey{}, true)
		ctx = context.WithValue(ctx, wsCredsKey{}, wsCreds{bearer: bearer, mockSub: mockSub})
		ctx = context.WithValue(ctx, subscriptionSlotsKey{}, make(chan struct{}, config.WSMaxSubscriptionsPerConn))
		// gqlgen closes the connection, subscriptions included, when this
		// context ends: with the token that opened it, or on a block.
		var cancel context.CancelFunc
		if expiresAt.IsZero() {
			ctx, cancel = context.WithCancel(ctx)
		} else {
			ctx, cancel = context.WithDeadline(ctx, expiresAt.Add(limits.tokenGrace))
		}
		ctx = context.WithValue(ctx, connCancelKey{}, cancel)
		ctx = transport.AppendCloseReason(ctx, "session ended: token expired or account blocked")
		if limits.blockCheck > 0 {
			go closeWhenBlocked(ctx, cancel, mw, limits.blockCheck)
		}
		// No ack payload: echoing connection_init would send the token back.
		return ctx, nil, nil
	}
}

// oversizeStatus answers 413 as soon as the server's body limit cuts the request
// off: gqlgen writes its error body with whatever status is set, by default 200.
type oversizeStatus struct {
	io.ReadCloser
	w http.ResponseWriter
}

func (b oversizeStatus) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		b.w.WriteHeader(http.StatusRequestEntityTooLarge)
	}
	return n, err //nolint:wrapcheck // io.EOF must pass through as is
}

// queryShapeLimit rejects a raw query that is too long, or that selects too
// many fields, before gqlgen parses, validates or caches it. Registered before
// the APQ extension, so a rejected query never enters the persisted-query
// cache either. The pre-parse costs about a millisecond at the token cap.
type queryShapeLimit struct{ maxBytes, maxFields int }

func (queryShapeLimit) ExtensionName() string { return "QueryShapeLimit" }

func (queryShapeLimit) Validate(graphql.ExecutableSchema) error { return nil }

func (l queryShapeLimit) MutateOperationParameters(_ context.Context, p *graphql.RawParams) *gqlerror.Error {
	if len(p.Query) > l.maxBytes {
		return resolver.ClientError(fmt.Sprintf("query exceeds %d bytes", l.maxBytes), "QUERY_TOO_LARGE",
			http.StatusRequestEntityTooLarge)
	}
	doc, err := parser.ParseQueryWithTokenLimit(&ast.Source{Input: p.Query}, config.GraphQLParserTokenLimit)
	if err != nil || doc == nil {
		return nil //nolint:nilerr // not ours to report: gqlgen's own parse returns this error
	}
	if countFields(doc, l.maxFields) > l.maxFields {
		return resolver.ClientError(fmt.Sprintf("query selects more than %d fields", l.maxFields), "QUERY_TOO_COMPLEX",
			http.StatusBadRequest)
	}
	return nil
}

// countFields counts the field selections the document expands to: a fragment
// counts again at every spread, because gqlgen's complexity walk visits it again
// and a chain of doubled spreads grows exponentially. The count stops just past
// limit; a fragment no operation reaches counts once, as written.
func countFields(doc *ast.QueryDocument, limit int) int {
	fragments := make(map[string]*ast.FragmentDefinition, len(doc.Fragments))
	for _, f := range doc.Fragments {
		fragments[f.Name] = f
	}
	expanded := map[string]int{}
	var count func(ast.SelectionSet) int
	countFragment := func(name string) int {
		n, seen := expanded[name]
		if f := fragments[name]; !seen && f != nil {
			expanded[name] = 0 // a cycle ends here; validation reports it
			n = count(f.SelectionSet)
			expanded[name] = n
		}
		return n
	}
	count = func(set ast.SelectionSet) int {
		n := 0
		for _, sel := range set {
			switch s := sel.(type) {
			case *ast.Field:
				n += 1 + count(s.SelectionSet)
			case *ast.InlineFragment:
				n += count(s.SelectionSet)
			case *ast.FragmentSpread:
				n += countFragment(s.Name)
			}
			if n > limit {
				return limit + 1
			}
		}
		return n
	}
	n := 0
	for _, op := range doc.Operations {
		n += count(op.SelectionSet)
	}
	for _, f := range doc.Fragments {
		if _, seen := expanded[f.Name]; !seen {
			n += countFragment(f.Name)
		}
	}
	return n
}

// wsOperationCharge spends one event of the upgrade request's rate budget per
// operation sent over a WebSocket, before any parse or validation work. HTTP
// operations are skipped: the RateLimit middleware already charged their
// request.
type wsOperationCharge struct{ limiter opLimiter }

func (wsOperationCharge) ExtensionName() string { return "WebsocketOperationCharge" }

func (wsOperationCharge) Validate(graphql.ExecutableSchema) error { return nil }

func (c wsOperationCharge) MutateOperationParameters(ctx context.Context, _ *graphql.RawParams) *gqlerror.Error {
	key, _ := ctx.Value(rateKeyKey{}).(string)
	if isWS, _ := ctx.Value(wsConnKey{}).(bool); !isWS || key == "" {
		return nil
	}
	if allowed, _ := c.limiter.Allow(ctx, key); allowed {
		return nil
	}
	return resolver.TooManyRequests()
}

// refreshWebsocketUser replaces the user of a WebSocket operation with the one
// its connection's credentials resolve to now. HTTP operations already got a
// fresh user from the auth middleware on their own request.
func refreshWebsocketUser(mw credsAuthenticator, present graphql.ErrorPresenterFunc) graphql.OperationMiddleware {
	return func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		creds, isWS := ctx.Value(wsCredsKey{}).(wsCreds)
		if !isWS {
			return next(ctx)
		}
		user, _, err := mw.AuthenticateCreds(ctx, creds.bearer, creds.mockSub)
		if err != nil {
			return refuse(present(ctx, err))
		}
		return next(auth.WithUser(ctx, user))
	}
}

// closeWhenBlocked ends a socket once its user is blocked, with the close code and
// reason a new one gets: a subscription runs no further operation that would notice. Any other failure is left alone: the token
// deadline covers expiry, and an outage must not drop every socket.
func closeWhenBlocked(ctx context.Context, cancel context.CancelFunc, mw credsAuthenticator, every time.Duration) {
	defer func() {
		if rec := recover(); rec != nil {
			_ = recoverPanic(ctx, rec)
		}
	}()
	creds, _ := ctx.Value(wsCredsKey{}).(wsCreds)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, _, err := mw.AuthenticateCreds(ctx, creds.bearer, creds.mockSub); errors.Is(err, auth.ErrBlocked) {
				// The first close frame wins, so gqlgen's own 1000 is not sent.
				if socket, ok := ctx.Value(wsSocketKey{}).(*wsSocket); ok && socket.conn != nil {
					_ = socket.conn.WriteClose(wsCloseUnauthorized, wsReasonBlocked)
				}
				cancel()
				return
			}
		}
	}
}

// limitSubscriptions caps the live subscriptions of one socket: each pins
// goroutines and a listener for as long as the socket lives. Done here, not in
// the resolvers, so a new subscription cannot forget it. Over plain HTTP a
// subscription would hold the request open outside this cap, so it is refused.
func limitSubscriptions(present graphql.ErrorPresenterFunc) graphql.OperationMiddleware {
	return func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		if op := graphql.GetOperationContext(ctx).Operation; op == nil || op.Operation != ast.Subscription {
			return next(ctx)
		}
		slots, isWS := ctx.Value(subscriptionSlotsKey{}).(chan struct{})
		if !isWS {
			return refuse(present(ctx, resolver.ClientError("subscriptions are served over WebSocket only",
				"SUBSCRIPTIONS_REQUIRE_WEBSOCKET", http.StatusBadRequest)))
		}
		select {
		case slots <- struct{}{}:
			context.AfterFunc(ctx, func() { <-slots }) // gqlgen ends ctx with the subscription
			return next(ctx)
		default:
			return refuse(present(ctx, resolver.ClientError("too many active subscriptions on this connection",
				"TOO_MANY_SUBSCRIPTIONS", http.StatusTooManyRequests)))
		}
	}
}

// refuse answers an operation with one error, already presented: an operation
// middleware's response bypasses the presenter, which adds the requestId and
// writes the log line. OneShot, not a bare response: a WebSocket keeps pulling
// the handler until it returns nil, so anything else would loop.
func refuse(err *gqlerror.Error) graphql.ResponseHandler {
	return graphql.OneShot(&graphql.Response{Errors: gqlerror.List{err}})
}

// recoverPanic turns a recovered resolver panic into a structured, correlated
// log line and the same user-facing message gqlgen's default returns.
func recoverPanic(ctx context.Context, err any) error {
	logger.From(ctx).LogAttrs(ctx, slog.LevelError, "graphql_panic",
		slog.Any("panic", err),
		slog.String("stack", string(debug.Stack())))
	return gqlerror.Errorf("internal system error")
}

// Playground returns the GraphQL IDE handler (replaces Altair).
func Playground(endpoint string) http.HandlerFunc {
	return playground.Handler("LiteEnd-Go GraphQL", endpoint)
}
