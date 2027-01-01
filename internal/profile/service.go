// Package profile owns profile persistence: find-or-create by OIDC subject,
// Redis caching, mock users, and profile updates. It is shared by the auth
// middleware and the GraphQL resolvers.
package profile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/logger"
	"github.com/uxname/liteend-go/internal/redis"
)

// ErrProfileNotFound is returned by FindBySub when no profile exists for the
// given OIDC subject (distinct from a real lookup error).
var ErrProfileNotFound = errors.New("profile not found")

// MockSub is the OIDC subject of the default development mock user.
const MockSub = "mock-oidc-sub"

// Querier is the subset of sqlc methods this service needs (eases testing).
type Querier interface {
	GetProfileByOIDCSub(ctx context.Context, oidcSub string) (sqlc.Profile, error)
	CreateProfile(ctx context.Context, oidcSub string) (sqlc.Profile, error)
	UpdateProfile(ctx context.Context, arg sqlc.UpdateProfileParams) (sqlc.UpdateProfileRow, error)
	CountProfiles(ctx context.Context) (int64, error)
	// SetProfileAccess is used for the development mock user only.
	SetProfileAccess(ctx context.Context, arg sqlc.SetProfileAccessParams) (sqlc.Profile, error)
}

// Cache is the caching behaviour the service needs (satisfied by redis.Client).
type Cache interface {
	GetString(ctx context.Context, key string) (string, error)
	SetString(ctx context.Context, key, value string, ttl time.Duration) error
	// AddString is SetString for a key that holds nothing yet.
	AddString(ctx context.Context, key, value string, ttl time.Duration) error
	Delete(ctx context.Context, keys ...string) error
}

// Service provides profile operations with caching.
type Service struct {
	q     Querier
	cache Cache
}

// New builds a profile Service.
func New(q Querier, cache Cache) *Service {
	return &Service{q: q, cache: cache}
}

func cacheKey(sub string) string { return config.ProfileCacheKeyPrefix + sub }

// FindOrCreateBySub returns the profile for an OIDC subject, creating it if
// absent. Results are cached in Redis for ProfileCacheTTL.
func (s *Service) FindOrCreateBySub(ctx context.Context, sub string) (sqlc.Profile, error) {
	if p, ok := s.fromCache(ctx, sub); ok {
		return p, nil
	}

	p, err := s.q.GetProfileByOIDCSub(ctx, sub)
	if errors.Is(err, pgx.ErrNoRows) {
		p, err = s.create(ctx, sub)
		if err != nil {
			return sqlc.Profile{}, err
		}
	} else if err != nil {
		return sqlc.Profile{}, fmt.Errorf("get profile: %w", err)
	}

	s.toCache(ctx, p, s.cache.AddString)
	return p, nil
}

// create inserts the profile for sub. The find-or-create race — a concurrent
// request inserting the same oidc_sub between our SELECT and this INSERT — is
// settled in SQL: CreateProfile is an upsert, so the loser gets the winner's row
// back rather than a unique violation. For that one caller the log line below
// says "created" about a row it did not create; both lines carry the same id.
func (s *Service) create(ctx context.Context, sub string) (sqlc.Profile, error) {
	p, err := s.q.CreateProfile(ctx, sub)
	if err != nil {
		return sqlc.Profile{}, fmt.Errorf("create profile: %w", err)
	}
	logger.From(ctx).Info("profile created", "profileId", p.ID)
	return p, nil
}

// FindBySub returns a profile by subject, or ErrProfileNotFound if none exists.
// Note: this is a read-through cache — on a cache miss it populates the Redis
// cache as a side effect (an intentional caching optimisation, not a mutation
// of the profile itself).
func (s *Service) FindBySub(ctx context.Context, sub string) (*sqlc.Profile, error) {
	if p, ok := s.fromCache(ctx, sub); ok {
		return &p, nil
	}
	p, err := s.q.GetProfileByOIDCSub(ctx, sub)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrProfileNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get profile: %w", err)
	}
	s.toCache(ctx, p, s.cache.AddString)
	return &p, nil
}

// FindOrCreateMockUser returns the default mock admin user, creating it once, and
// stores [USER, ADMIN] on it: lists and the last-administrator guard read the
// row. Only development calls it (auth.Middleware with mock auth on). The avatar
// is whatever is stored, so upload and removal behave as they do for a real user.
func (s *Service) FindOrCreateMockUser(ctx context.Context) (sqlc.Profile, error) {
	p, err := s.q.GetProfileByOIDCSub(ctx, MockSub)
	if errors.Is(err, pgx.ErrNoRows) {
		p, err = s.create(ctx, MockSub)
		if err != nil {
			return sqlc.Profile{}, err
		}
	} else if err != nil {
		return sqlc.Profile{}, fmt.Errorf("get mock user: %w", err)
	}
	if slices.Contains(p.Roles, sqlc.ProfileRoleUSER) && slices.Contains(p.Roles, sqlc.ProfileRoleADMIN) {
		return p, nil
	}
	p, err = s.q.SetProfileAccess(ctx, sqlc.SetProfileAccessParams{
		ID:      p.ID,
		Roles:   []sqlc.ProfileRole{sqlc.ProfileRoleUSER, sqlc.ProfileRoleADMIN},
		Blocked: p.BlockedAt.Valid,
	})
	if err != nil {
		return sqlc.Profile{}, fmt.Errorf("set mock user roles: %w", err)
	}
	s.expire(ctx, MockSub)
	return p, nil
}

// UpdateParams describes a profile update (nil fields are left unchanged).
type UpdateParams struct {
	AvatarURL   *string
	DisplayName *string
	Bio         *string
}

// Update applies a partial update by profile id, then invalidates the cache so
// subsequent reads reflect the change (prevents stale-cache after update). It also
// returns the avatar value this update replaced (the current one if unchanged).
func (s *Service) Update(
	ctx context.Context, id int32, sub string, in UpdateParams,
) (sqlc.Profile, *string, error) {
	// A nil field keeps its value; an empty or blank one is stored as NULL, "not set" —
	// the SQL does it (UpdateProfile in db/queries/profile.sql), so every caller gets it.
	row, err := s.q.UpdateProfile(ctx, sqlc.UpdateProfileParams{
		ID:          id,
		AvatarUrl:   in.AvatarURL,
		DisplayName: in.DisplayName,
		Bio:         in.Bio,
	})
	if err != nil {
		return sqlc.Profile{}, nil, fmt.Errorf("update profile: %w", err)
	}
	s.expire(ctx, sub)
	return row.Profile, row.PreviousAvatarUrl, nil
}

// expire drops the cached copy after a write and holds its key empty for a while,
// so a read that started before the write cannot put the old row back (reads only
// add). Writing the new row instead let two racing writes finish in the wrong
// order, and a profile edit could then cache its owner as not yet blocked.
func (s *Service) expire(ctx context.Context, sub string) {
	// The write has happened: a caller who gave up must not leave the old copy.
	ctx = context.WithoutCancel(ctx)
	if err := s.cache.SetString(ctx, cacheKey(sub), "", config.ProfileCacheHoldTTL); err != nil {
		logger.From(ctx).Error("profile cache not expired: the old copy may be served until its TTL", "error", err)
		s.invalidate(ctx, sub)
	}
}

// Count returns the total number of profiles (used by the debug resolver).
func (s *Service) Count(ctx context.Context) (int64, error) {
	return s.q.CountProfiles(ctx)
}

func (s *Service) fromCache(ctx context.Context, sub string) (sqlc.Profile, bool) {
	raw, err := s.cache.GetString(ctx, cacheKey(sub))
	if err != nil {
		// A miss is the normal case and stays silent. Anything else means Redis is
		// failing: the caller still gets its profile from the database, but without
		// this line every authenticated request would quietly start hitting it.
		if !errors.Is(err, redis.ErrCacheMiss) {
			logger.From(ctx).Warn("profile cache read failed", "error", err)
		}
		return sqlc.Profile{}, false
	}
	if raw == "" { // held empty by expire
		return sqlc.Profile{}, false
	}
	var p sqlc.Profile
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		logger.From(ctx).Warn("invalid JSON in profile cache, dropping")
		_ = s.cache.Delete(ctx, cacheKey(sub))
		return sqlc.Profile{}, false
	}
	return p, true
}

// toCache stores p with put: SetString after a write, AddString after a read, so a
// read that started before an update cannot put the old profile back over it.
func (s *Service) toCache(
	ctx context.Context, p sqlc.Profile, put func(context.Context, string, string, time.Duration) error,
) {
	raw, err := json.Marshal(p)
	if err != nil {
		return
	}
	if err := put(ctx, cacheKey(p.OidcSub), string(raw), config.ProfileCacheTTL); err != nil {
		logger.From(ctx).Warn("profile cache set failed", "error", err)
	}
}

func (s *Service) invalidate(ctx context.Context, sub string) {
	// A failed invalidation is worse than a failed cache write (which toCache
	// already logs): the user saves a change and keeps being served the old
	// profile until the TTL expires, with nothing in the log to explain it.
	if err := s.cache.Delete(ctx, cacheKey(sub)); err != nil {
		logger.From(ctx).Warn("profile cache invalidation failed", "error", err)
	}
}
