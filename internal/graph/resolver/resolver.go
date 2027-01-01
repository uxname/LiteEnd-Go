// Package resolver implements the GraphQL resolvers.
package resolver

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/profile"
)

//go:generate go run github.com/99designs/gqlgen generate

// startTime marks process start for the debug resolver's uptime. It lives here
// (not in schema.resolvers.go) because gqlgen regeneration only preserves
// resolver method bodies, not arbitrary package-level declarations.
var startTime = time.Now() //nolint:gochecknoglobals // process start for uptime; must survive gqlgen regen

// ProfileService is the profile domain behaviour the resolvers depend on.
type ProfileService interface {
	Update(ctx context.Context, id int32, sub string, in profile.UpdateParams) (sqlc.Profile, *string, error)
	Count(ctx context.Context) (int64, error)
}

// ClientError is a GraphQL error with a client-facing code, which the error
// presenter neither masks nor logs as internal.
func ClientError(msg, code string, status int) *gqlerror.Error {
	return &gqlerror.Error{Message: msg, Extensions: map[string]any{"code": code, "statusCode": status}}
}

// TooManyRequests is the refusal of a spent rate budget.
func TooManyRequests() *gqlerror.Error {
	return ClientError("Too Many Requests", "TOO_MANY_REQUESTS", http.StatusTooManyRequests)
}

// ProfilePubSub publishes/subscribes profile-updated events.
type ProfilePubSub interface {
	Publish(ctx context.Context, p sqlc.Profile) error
	SubscribeForUser(ctx context.Context, userID int32) <-chan sqlc.Profile
}

// FileLinks turns stored file references into links a browser can use, and back.
// Implemented by *upload.Service. It exists because a link is not a stored
// value: in private file mode every read issues a fresh, expiring one.
type FileLinks interface {
	// LinkFor is the download URL for an object key, signed when files are private.
	LinkFor(ctx context.Context, key string) (string, error)
	// KeyFromLink extracts the object key from a link of ours (signed or not),
	// reporting false for anything pointing elsewhere — an OIDC picture, say.
	KeyFromLink(link string) (string, bool)
	// PermanentLink is the non-expiring form of a key, the one kept in the database.
	PermanentLink(key string) string
	// OwnedBy reports whether the object under key was uploaded by this profile.
	OwnedBy(ctx context.Context, key string, profileID int32) (bool, error)
	// DeleteOwned removes the file for good, only if this profile uploaded it.
	DeleteOwned(ctx context.Context, key string, profileID int32) error
}

// Enqueuer adds jobs to the background queue (wired in the queue phase).
type Enqueuer interface {
	AddTestJob(ctx context.Context, userID int32, message string) error
}

// RateLimiter spends one event of a named budget (redis.Limiter).
type RateLimiter interface {
	Allow(ctx context.Context, key string) (allowed bool, retryAfter time.Duration)
}

// Translator resolves i18n messages (wired in the i18n phase).
type Translator interface {
	Translate(ctx context.Context, key string, args map[string]string) string
}

// ProfileAdmin is what an administrator does to other people's profiles.
type ProfileAdmin interface {
	List(ctx context.Context, p profile.ListParams) ([]profile.Listed, error)
	Count(ctx context.Context, f profile.Filter) (int64, error)
	SetRoles(ctx context.Context, actorID, id int32, roles []sqlc.ProfileRole) (sqlc.Profile, error)
	SetBlocked(ctx context.Context, actorID, id int32, blocked bool) (sqlc.Profile, error)
}

// Resolver is the root resolver holding all dependencies.
type Resolver struct {
	Profiles ProfileService
	Admin    ProfileAdmin
	PubSub   ProfilePubSub
	Queue    Enqueuer
	// JobQuota is the per-user budget for addTestJob (nil: unlimited, tests).
	JobQuota RateLimiter
	I18n     Translator
	Files    FileLinks
	Log      *slog.Logger
}
