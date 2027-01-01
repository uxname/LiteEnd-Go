package resolver

import (
	"context"
	"fmt"
	"strconv"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/graph/model"
	"github.com/uxname/liteend-go/internal/profile"
)

// toModelProfile converts a persistence Profile into the GraphQL model. The
// avatar is the one field that is not stored the way it is served — see
// avatarLink.
func (r *Resolver) toModelProfile(ctx context.Context, p sqlc.Profile) *model.Profile {
	return &model.Profile{
		ID:          strconv.FormatInt(int64(p.ID), 10),
		CreatedAt:   p.CreatedAt.Time,
		UpdatedAt:   p.UpdatedAt.Time,
		OidcSub:     p.OidcSub,
		Roles:       p.Roles,
		Permissions: auth.PermissionsOf(p.Roles),
		AvatarURL:   r.avatarLink(ctx, p.ID, p.AvatarUrl),
		DisplayName: p.DisplayName,
		Bio:         p.Bio,
	}
}

// avatarLink turns the stored avatar reference into a URL the browser can load.
//
// A reference to our own storage is re-signed on every read: in private file
// mode the stored form is a bare address the storage refuses, and the signature
// that makes it work expires (config.FILE_LINK_TTL_MINUTES). Anything else — an
// OIDC `picture`, the mock avatar — is somebody else's URL and is passed
// through untouched. A signing failure hides the avatar rather than failing the
// whole profile read, and says so in the log.
//
// Ownership is checked here too, not only in storedAvatar: that keeps "we sign
// only your own files" true even if avatar_url ever gets a second writer (an
// import, an admin edit, an IdP picture sync).
func (r *Resolver) avatarLink(ctx context.Context, profileID int32, stored *string) *string {
	if stored == nil || r.Files == nil {
		return stored
	}
	key, ours := r.Files.KeyFromLink(*stored)
	if !ours {
		return stored
	}
	owned, err := r.Files.OwnedBy(ctx, key, profileID)
	if err != nil || !owned {
		r.Log.Warn("stored avatar is not the profile's own file; not signing it", "key", key, "error", err)
		return nil
	}
	link, err := r.Files.LinkFor(ctx, key)
	if err != nil {
		r.Log.Warn("avatar link could not be signed", "key", key, "error", err.Error())
		return nil
	}
	return &link
}

// storedAvatar is the inverse: the permanent form of whatever link the client
// sent back. A client hands back the link it just got from POST /upload —
// signature, expiry and all — and storing that would store a value that stops
// working. Links to other hosts are kept as they are.
//
// It is also where the file is checked to be the caller's. A key is not a
// secret: it rides in every link we hand out, so it can be read off a
// screenshot or an expired URL. Without this check, naming someone else's key
// as your avatar would have the API sign a fresh, working link for it — which
// would make "a leaked link stops working" true only for people without an
// account.
func (r *Resolver) storedAvatar(ctx context.Context, profileID int32, link *string) (*string, error) {
	if link == nil || r.Files == nil {
		return link, nil
	}
	key, ours := r.Files.KeyFromLink(*link)
	if !ours {
		return link, nil
	}
	owned, err := r.Files.OwnedBy(ctx, key, profileID)
	if err != nil {
		return nil, fmt.Errorf("check avatar ownership: %w", err)
	}
	if !owned {
		return nil, badInput("avatarUrl must be a file you uploaded")
	}
	permanent := r.Files.PermanentLink(key)
	return &permanent, nil
}

// saveProfile is the one write path of a user's own profile: update, delete the
// avatar file it replaced, publish profileUpdated.
func (r *Resolver) saveProfile(
	ctx context.Context, user *sqlc.Profile, in profile.UpdateParams,
) (*model.Profile, error) {
	updated, previous, err := r.Profiles.Update(ctx, user.ID, user.OidcSub, in)
	if err != nil {
		return nil, err
	}
	r.deleteReplacedAvatar(ctx, user.ID, previous, updated.AvatarUrl)
	if r.PubSub != nil {
		if err := r.PubSub.Publish(ctx, updated); err != nil {
			r.Log.Warn("publish profileUpdated failed", "error", err)
		}
	}
	return r.toModelProfile(ctx, updated), nil
}

// deleteReplacedAvatar runs only after the database accepted the new value. A
// failure is logged, never returned: the profile change has already happened.
//
// shortcut: a concurrent request of the same user that sets the old file back
// between its ownership check and this delete is left with no avatar; reference
// counting or a row lock across both is needed if that ever matters.
func (r *Resolver) deleteReplacedAvatar(ctx context.Context, profileID int32, previous, current *string) {
	if previous == nil || r.Files == nil {
		return
	}
	key, ours := r.Files.KeyFromLink(*previous)
	if !ours {
		return
	}
	if current != nil {
		if kept, ok := r.Files.KeyFromLink(*current); ok && kept == key {
			return
		}
	}
	if err := r.Files.DeleteOwned(ctx, key, profileID); err != nil {
		r.Log.Warn("replaced avatar was not deleted", "key", key, "user_id", profileID, "error", err.Error())
	}
}
