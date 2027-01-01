package config

import "time"

// Limits, timeouts and defaults the app is tuned with; every value is a constant,
// so a change is a reviewed commit, not an environment variable.
const (
	// RateLimitMax is the maximum number of requests allowed per RateLimitWindow.
	RateLimitMax = 100
	// RateLimitWindow is the sliding window for rate limiting.
	RateLimitWindow = time.Minute

	// BodyLimit is the maximum accepted request body size (10 MiB).
	BodyLimit = 10 * 1024 * 1024

	// HeapThresholdMB is the heap reading above which readiness reports the heap
	// as elevated. Diagnostics only — it does not affect the readiness verdict.
	HeapThresholdMB = 150
	// HealthCheckTimeout bounds the whole /readyz probe (all dependency pings).
	HealthCheckTimeout = 5 * time.Second
	// ReadinessCacheTTL is how long /readyz reuses its dependency verdict.
	ReadinessCacheTTL = time.Second

	// FallbackRequestID is used when no request id is present.
	FallbackRequestID = "unknown"

	// GraphQL handler tuning.
	// GraphQLComplexityLimit caps the cost of a single operation, bounding
	// resource use from deeply nested or expensive queries.
	GraphQLComplexityLimit = 200
	// GraphQLQueryCacheSize is the LRU size for parsed query documents. An entry
	// retains its query text, so the cache holds at most this many times
	// GraphQLMaxQueryBytes.
	GraphQLQueryCacheSize = 1000
	// GraphQLMaxQueryBytes caps a raw query before it is parsed or cached.
	GraphQLMaxQueryBytes = 128 << 10
	// GraphQLMaxFields caps the field selections of one query (a fragment
	// counts at every spread): validation of repeated selections is quadratic, and
	// the complexity walk re-visits a fragment per spread.
	GraphQLMaxFields = 500
	// GraphQLParserTokenLimit caps the tokens the parser reads, bounding the
	// super-linear validation cost of dense queries.
	GraphQLParserTokenLimit = 5000
	// GraphQLAPQCacheSize is the LRU size for automatic persisted queries.
	GraphQLAPQCacheSize = 100
	// WSKeepAlivePingInterval is the keep-alive interval of the legacy
	// graphql-ws subprotocol (graphql-transport-ws uses WSPingPongInterval).
	WSKeepAlivePingInterval = 10 * time.Second
	// WSInitTimeout is how long a new WebSocket may take to send connection_init.
	WSInitTimeout = 10 * time.Second
	// WSPingPongInterval is how often the server pings a graphql-transport-ws
	// socket; one that misses a pong for twice this long is closed.
	WSPingPongInterval = 25 * time.Second
	// WSBlockCheckInterval is how often an open socket checks that its user has
	// not been blocked since connection_init.
	WSBlockCheckInterval = 30 * time.Second
	// WSMaxSubscriptionsPerConn caps the live subscriptions of one WebSocket.
	WSMaxSubscriptionsPerConn = 10
	// WSMaxConnsPerUser caps the open WebSockets of one user on one replica (a few
	// browser tabs, with room to spare).
	WSMaxConnsPerUser = 20
	// WSPayloadReadLimit caps a single WebSocket frame, matching the query cap.
	WSPayloadReadLimit = 128 << 10

	// DevPagesRateLimit is each client address's per-minute budget on the Basic
	// Auth dev pages (/dev, /playground, /docs, /openapi.yaml).
	DevPagesRateLimit = 20

	// QueueDBPoolMax is the size of the job queue's own pool, per copy: one
	// connection listens for new jobs, the rest serve River and the handlers.
	QueueDBPoolMax = 5

	// ProfileStatsInterval is the period of the example periodic job.
	ProfileStatsInterval = time.Hour

	// TestJobMessageMaxLen bounds an addTestJob message (it becomes queue data).
	TestJobMessageMaxLen = 512
	// TestJobsPerMinute is each user's addTestJob budget.
	TestJobsPerMinute = 30

	// PageSizeDefault and PageSizeMax bound one page of any list field.
	PageSizeDefault = 20
	PageSizeMax     = 100
	// ListSearchMaxLen bounds a list's search text, in characters.
	ListSearchMaxLen = 100

	// Profile field limits (enforced before persistence).
	ProfileDisplayNameMaxLen = 100
	ProfileBioMaxLen         = 1000
	ProfileAvatarURLMaxLen   = 2048

	// HTTP server timeouts. ReadHeaderTimeout caps slow header sends; ReadTimeout
	// and WriteTimeout bound the full request/response (Slow Loris protection);
	// IdleTimeout reaps idle keep-alive connections. ShutdownTimeout bounds the
	// graceful-shutdown drain.
	ServerReadHeaderTimeout = 10 * time.Second
	ServerReadTimeout       = 10 * time.Second
	ServerWriteTimeout      = 30 * time.Second
	ServerIdleTimeout       = 60 * time.Second
	ServerShutdownTimeout   = 15 * time.Second
	// ServerMaxHeaderBytes caps request headers (Go's default is 1 MiB); a
	// bearer JWT is a few KiB.
	ServerMaxHeaderBytes = 64 << 10

	// OIDCHTTPTimeout bounds JWKS/issuer fetches so a hung issuer cannot stall
	// every authenticated request indefinitely.
	OIDCHTTPTimeout = 5 * time.Second

	// OIDCJWKSRefreshMinInterval is the least time between two JWKS fetches
	// triggered by tokens naming an unknown key id (key rotation still lands
	// within this interval; invented kids cost the IdP nothing).
	OIDCJWKSRefreshMinInterval = 30 * time.Second
	// OIDCJWKSRetryInterval spaces JWKS fetch attempts while none has
	// succeeded yet (the IdP down at boot).
	OIDCJWKSRetryInterval = time.Second
	// OIDCJWKSMaxAge is how long a loaded JWKS is trusted before it is re-read,
	// so a key the IdP removed stops verifying within this window.
	OIDCJWKSMaxAge = 10 * time.Minute

	// OIDCClockSkew is how far this server's clock may run ahead of the issuer's
	// before valid tokens start being rejected. A token that expired less than
	// this ago is still accepted; past it, it is not. Without the tolerance a
	// second of drift between two hosts logs users out at random.
	OIDCClockSkew = 60 * time.Second

	// Redis tuning.
	RedisConnectTimeout = 10 * time.Second
	RedisRetryMaxDelay  = 3 * time.Second
	RedisRetryBaseDelay = 200 * time.Millisecond
	// RedisRequestTimeout bounds a Redis call a request can do without (rate limit,
	// profile cache, profile events), so a hung Redis slows requests instead of
	// stalling them.
	RedisRequestTimeout = 500 * time.Millisecond

	// Database tuning.
	DBConnectTimeout = 10 * time.Second
	DBIdleTimeout    = 30 * time.Second
	DBRetryMaxDelay  = 5 * time.Second
	DBRetryBaseDelay = 1 * time.Second
	DBMaxRetries     = 5
	// DBStatementTimeout caps any single SQL statement at the server, so a hung
	// or runaway query cannot hold a pooled connection indefinitely and exhaust
	// the pool (cascading failure protection).
	DBStatementTimeout = 30 * time.Second
	// DBQueryTimeout bounds one query on the application's side, waiting for a
	// connection included. DBStatementTimeout is enforced by the server, so a
	// frozen one enforces nothing.
	DBQueryTimeout = 10 * time.Second
	// DBMaxConnLifetime recycles connections periodically so the pool recovers
	// from stale server-side state and rebalances across replicas.
	DBMaxConnLifetime = time.Hour
	// DBHealthCheckPeriod is how often the pool probes idle connections.
	DBHealthCheckPeriod = time.Minute
	// DBSlowQueryThreshold is the duration above which a query is logged (at
	// Warn, with its SQL and duration). Logging every query would drown the log
	// and leak arguments; logging none leaves "the site is slow" undiagnosable.
	DBSlowQueryThreshold = 200 * time.Millisecond

	// FileUploadTimeout bounds a single upload request.
	FileUploadTimeout = 30 * time.Second

	// ProfileCacheTTL is how long a profile — roles included — is served from
	// Redis. It is also how long a role changed directly in the database keeps
	// its old effect (see .agents/OPERATIONS.md, "Changing a role").
	ProfileCacheTTL = 5 * time.Minute
	// ProfileCacheHoldTTL is how long a written profile stays out of the cache: longer
	// than any read that started before the write can still take.
	ProfileCacheHoldTTL = DBQueryTimeout + 5*time.Second
	// ProfileCacheKeyPrefix is the Redis key prefix for cached profiles.
	ProfileCacheKeyPrefix = "profile:sub:"

	// Upload limits: one file and one request.
	UploadMaxFileSize = 5 * 1024 * 1024
	UploadMaxFiles    = 10
	// UploadMaxFilenameBytes bounds the client filename kept as metadata.
	UploadMaxFilenameBytes = 255
	// UploadFilesPerHour is each user's budget of stored files.
	UploadFilesPerHour = 100
	// UploadMaxConcurrent caps the uploads one replica buffers in memory at once.
	UploadMaxConcurrent = 16
	// UploadMaxConcurrentPerUser is one user's share of them: a slot is held while
	// the body arrives, so without it one account could occupy a replica for free.
	UploadMaxConcurrentPerUser = 3

	// File visibility modes, the two values FILE_VISIBILITY takes.
	// Private is the default: files are reachable only through a signed link.
	FileVisibilityPrivate = "private"
	FileVisibilityPublic  = "public"

	// MaxFileLinkTTL is the longest a signed link may live — the AWS SigV4
	// limit, which every S3-compatible store enforces. Asking for more produces
	// links the storage refuses, so the config is rejected at boot instead.
	MaxFileLinkTTL = 7 * 24 * time.Hour
)
