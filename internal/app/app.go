// Package app wires all components into a runnable application. It is used by
// the server entrypoint and by integration tests, so both exercise identical
// wiring.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db"
	"github.com/uxname/liteend-go/internal/devtools"
	"github.com/uxname/liteend-go/internal/graph"
	"github.com/uxname/liteend-go/internal/graph/resolver"
	"github.com/uxname/liteend-go/internal/health"
	appi18n "github.com/uxname/liteend-go/internal/i18n"
	appmw "github.com/uxname/liteend-go/internal/middleware"
	"github.com/uxname/liteend-go/internal/profile"
	"github.com/uxname/liteend-go/internal/queue"
	"github.com/uxname/liteend-go/internal/redis"
	"github.com/uxname/liteend-go/internal/server"
	"github.com/uxname/liteend-go/internal/upload"
)

// App bundles the assembled server with a cleanup function.
type App struct {
	Server  *server.Server
	cleanup []func()
}

// Close releases all resources (db, redis, queue worker) in reverse order.
func (a *App) Close() {
	for i := len(a.cleanup) - 1; i >= 0; i-- {
		a.cleanup[i]()
	}
}

// Build assembles the full application: migrations, db, redis, services, auth,
// GraphQL, REST upload, queue worker, and dev tools.
func Build(ctx context.Context, cfg *config.Config, log *slog.Logger) (*App, error) {
	app := &App{}

	if err := db.Migrate(ctx, cfg, log); err != nil {
		return nil, err
	}

	database, err := db.New(ctx, cfg)
	if err != nil {
		return nil, err
	}
	app.cleanup = append(app.cleanup, database.Close)

	rdb, err := redis.New(ctx, cfg)
	if err != nil {
		app.Close()
		return nil, err
	}
	app.cleanup = append(app.cleanup, func() { _ = rdb.Close() })

	srv := server.New(cfg, log, rdb.Raw())

	// Queue. Built before the services: creating a profile enqueues a job. Its
	// workers get a pool of their own, so they cannot starve the requests.
	queueCfg := *cfg
	queueCfg.DBPoolMax = config.QueueDBPoolMax
	queueDB, err := db.New(ctx, &queueCfg)
	if err != nil {
		app.Close()
		return nil, err
	}
	app.cleanup = append(app.cleanup, queueDB.Close)
	jobs, err := queue.New(database, queueDB, log, config.ProfileStatsInterval)
	if err != nil {
		app.Close()
		return nil, err
	}

	// Domain services.
	profiles := profile.New(jobs.ProfileStore(), rdb)
	pubsub := profile.NewPubSub(rdb, log)
	pubsub.Start(ctx)
	// Registered after Redis, so it runs first: the subscription closes before
	// the client it lives on.
	app.cleanup = append(app.cleanup, pubsub.Stop)

	// Auth.
	verifier := auth.NewVerifier(cfg)
	mockEnabled := cfg.OIDCMockEnabled && !cfg.IsProduction()
	if mockEnabled {
		// Loud on purpose: in this mode any request without credentials is an
		// ADMIN and x-mock-sub impersonates any profile.
		log.Warn("oidc_mock_enabled: anonymous requests act as ADMIN; never expose this instance",
			"node_env", cfg.Env)
	}
	authMW := auth.NewMiddleware(verifier, profiles, mockEnabled)

	// Workers. Registered after the database, so they stop before it closes.
	if err := jobs.Start(ctx); err != nil {
		app.Close()
		return nil, err
	}
	app.cleanup = append(app.cleanup, jobs.Stop)

	// i18n.
	translator, err := appi18n.New(log)
	if err != nil {
		app.Close()
		return nil, err
	}

	// Uploads. Built before the resolvers: a profile avatar is a file, and the
	// resolver asks this service for the link to serve it under.
	uploadSvc, err := upload.New(cfg, database.Queries)
	if err != nil {
		app.Close()
		return nil, err
	}

	res := &resolver.Resolver{
		Profiles: profiles,
		Admin:    profile.NewAdmin(database.Queries, profile.DBTx(database), profiles),
		PubSub:   pubsub,
		Queue:    jobs,
		JobQuota: rdb.Limiter(config.TestJobsPerMinute, time.Minute),
		I18n:     translator,
		Files:    uploadSvc,
		Log:      log,
	}
	mountRoutes(srv.Router(), routes(cfg, database, rdb, authMW, translator, res, uploadSvc))

	app.Server = srv
	return app, nil
}

// routes turns the assembled services into the handlers mountRoutes registers.
func routes(
	cfg *config.Config, database *db.DB, rdb *redis.Client, authMW *auth.Middleware,
	translator *appi18n.Translator, res *resolver.Resolver, uploadSvc *upload.Service,
) routeDeps {
	return routeDeps{
		live:  health.Live(),
		ready: health.New(database, rdb).Ready(),
		graphql: graph.NewHandler(res, authMW, rdb.Limiter(config.RateLimitMax, config.RateLimitWindow),
			cfg.IsProduction(), cfg.CORSOrigin),
		graphqlMW:  []func(http.Handler) http.Handler{translator.Middleware, authMW.Optional},
		upload:     upload.NewHandler(uploadSvc, rdb.Limiter(config.UploadFilesPerHour, time.Hour)),
		uploadAuth: authMW.RequireAuth,
		devAuth:    devGate(rdb.Limiter(config.DevPagesRateLimit, time.Minute), cfg),
		devLinks:   devLinks(cfg),
	}
}

// routeDeps carries the handlers and middleware that mountRoutes needs. It
// decouples route topology from dependency wiring, so the route set can be
// enumerated in a test (against the OpenAPI spec) without live DB/Redis.
type routeDeps struct {
	live       http.Handler
	ready      http.Handler
	graphql    http.Handler
	graphqlMW  []func(http.Handler) http.Handler
	upload     *upload.Handler
	uploadAuth func(http.Handler) http.Handler
	devAuth    func(http.Handler) http.Handler
	devLinks   []devtools.Link
}

// devGate throttles the dev pages per IP before checking their Basic Auth, so
// the password cannot be guessed at the general API rate.
func devGate(l appmw.Allower, cfg *config.Config) func(http.Handler) http.Handler {
	throttle := appmw.PerIP(l, "dev")
	auth := appmw.BasicAuth("liteend dev tools", cfg.AdminUser, cfg.AdminPassword)
	return func(next http.Handler) http.Handler { return throttle(auth(next)) }
}

// mountRoutes registers every HTTP route. This is the single source of truth
// for the app's route topology (Build and the route-sync test both use it).
func mountRoutes(r chi.Router, d routeDeps) {
	// Public REST endpoints (documented in openapi.yaml).
	//
	// Liveness and readiness are deliberately different handlers: an orchestrator
	// restarts a container that fails /livez, so /livez must not depend on the
	// database, or one database blip would restart every replica at once. /readyz
	// is what a proxy gates traffic on.
	r.Get("/livez", d.live.ServeHTTP)
	r.Get("/readyz", d.ready.ServeHTTP)
	d.upload.Register(r, d.uploadAuth) // POST /upload

	// GraphQL (POST + WS).
	r.With(d.graphqlMW...).Handle("/graphql", d.graphql)

	// Dev tools & API docs. These pages load CDN assets + inline scripts, so they
	// run under a relaxed CSP (the strict policy still applies to the API), and
	// require Basic Auth — no anonymous access.
	r.With(d.devAuth, devtools.RelaxCSP).Get("/playground", graph.Playground("/graphql"))
	r.With(d.devAuth, devtools.RelaxCSP).Get("/dev", devtools.DevLauncher(d.devLinks))
	r.With(d.devAuth, devtools.RelaxCSP).Get("/docs", devtools.ScalarUI("/openapi.yaml"))
	r.With(d.devAuth).Get("/openapi.yaml", devtools.OpenAPISpec())

	// Silence the browser's automatic favicon request.
	r.Get("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
}

// devLinks builds the links shown on the /dev launcher page.
func devLinks(cfg *config.Config) []devtools.Link {
	return []devtools.Link{
		{Title: "GraphQL Playground", Desc: "Explore & run GraphQL queries/subscriptions", URL: "/playground", Icon: "◈"},
		{Title: "API Reference (Scalar)", Desc: "REST API reference", URL: "/docs", Icon: "❡"},
		{Title: "Readiness", Desc: "DB and Redis decide it; heap is shown, not judged (liveness: /livez)", URL: "/readyz", Icon: "♥"},
		{Title: "pgweb (DB browser)", Desc: "Browse Postgres tables — Prisma Studio analog", URL: localhostURL(cfg.DBStudioPort), Icon: "⛁"},
		{Title: "RedisInsight", Desc: "Inspect Redis keys & streams", URL: localhostURL(cfg.RedisStudioPort), Icon: "⚡"},
		{Title: "River UI (queue dashboard)", Desc: "Background jobs — Bull Board analog", URL: localhostURL(cfg.RiverUIPort), Icon: "⚙"},
		{Title: "Garage Web UI (S3 browser)", Desc: "Browse buckets & uploaded files", URL: localhostURL(cfg.S3StudioPort), Icon: "☁"},
	}
}

// localhostURL builds a browser-reachable URL for a companion service that is
// published on the host loopback at the given port.
func localhostURL(port int) string {
	return fmt.Sprintf("http://localhost:%d", port)
}
