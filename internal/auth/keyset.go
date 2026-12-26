package auth

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"

	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/logger"
)

// maxJWKSBytes bounds a JWKS response; real ones are a few KiB.
const maxJWKSBytes = 1 << 20

// cachedKeySet is an oidc.KeySet that verifies against the last fetched JWKS
// and refetches it only when a token names a key id it does not know — and
// then at most once per minInterval. go-oidc's RemoteKeySet refetches on every
// such miss, which turned each anonymous token with an invented kid into one
// outbound request to the IdP. A bad signature under a known kid never
// triggers a fetch: the key set is not what is wrong.
type cachedKeySet struct {
	uri         string
	client      *http.Client
	minInterval time.Duration // between refetches triggered by a kid miss
	retryEvery  time.Duration // between attempts while no JWKS has loaded yet
	maxAge      time.Duration // a loaded JWKS is re-read after this, so removed keys stop verifying

	mu        sync.Mutex
	keys      *oidc.StaticKeySet
	kids      map[string]bool
	fetchedAt time.Time     // start of the last attempt
	loadedAt  time.Time     // last success
	failedAt  time.Time     // end of the last attempt if it failed, zero otherwise
	fetching  chan struct{} // closed when the attempt in flight ends, nil without one
}

// uncheckedTokenKey carries a *bool that VerifySignature sets when the token was
// refused only because its key could not be fetched. go-oidc flattens the key
// set's error to text, so the caller cannot tell from the error itself.
type uncheckedTokenKey struct{}

func newCachedKeySet(uri string, client *http.Client, minInterval time.Duration) *cachedKeySet {
	return &cachedKeySet{
		uri: uri, client: client, minInterval: minInterval,
		retryEvery: config.OIDCJWKSRetryInterval, maxAge: config.OIDCJWKSMaxAge,
	}
}

// VerifySignature implements oidc.KeySet.
func (s *cachedKeySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	keys, outage := s.keysFor(ctx, keyID(jwt))
	var payload []byte
	err := errors.New("jwks not loaded yet")
	if keys != nil {
		payload, err = keys.VerifySignature(ctx, jwt)
	}
	if err != nil {
		if unchecked, ok := ctx.Value(uncheckedTokenKey{}).(*bool); ok {
			*unchecked = outage
		}
		return nil, fmt.Errorf("verify signature: %w", err)
	}
	return payload, nil
}

// keysFor returns the key set to check a token naming kid with, refetching it
// first when due; outage reports that the set lacks kid because a fetch failed.
//
// One caller fetches, outside mu, and the others wait for its answer: a set past
// maxAge may still hold a key the IdP removed. The exception is a set whose last
// refetch has just failed: the IdP is known to be down, and tokens under a known
// key go on without waiting, or a hung IdP would stall every request.
func (s *cachedKeySet) keysFor(ctx context.Context, kid string) (keys *oidc.StaticKeySet, outage bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	missing := s.missing(kid)
	stale := s.keys != nil && now.Sub(s.loadedAt) >= s.maxAge
	// Before the first load there is nothing to verify with, but the IdP may
	// be down from boot: retry on a short timer instead of once per token.
	wait := s.minInterval
	if s.keys == nil {
		wait = s.retryEvery
	}
	since := now.Sub(s.fetchedAt)
	switch {
	case s.fetching != nil:
		// Twice the timeout: a failed attempt, then the one in flight now.
		knownDown := now.Sub(s.failedAt) < 2*s.client.Timeout
		if missing || (stale && !knownDown) {
			if !s.await(ctx, s.fetching) {
				return nil, true
			}
		}
	// A stale set is re-read once per maxAge anyway, so only a failing
	// re-read is spaced out (by retryEvery), not held to minInterval.
	case (missing && since >= wait) || (stale && since >= s.retryEvery):
		s.fetchedAt = now
		s.refresh(ctx)
	}
	return s.keys, s.missing(kid) && !s.failedAt.IsZero()
}

func (s *cachedKeySet) missing(kid string) bool { return s.keys == nil || kid == "" || !s.kids[kid] }

// await releases mu until done closes; false means the caller hung up first.
func (s *cachedKeySet) await(ctx context.Context, done <-chan struct{}) bool {
	s.mu.Unlock()
	defer s.mu.Lock()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// refresh refetches the key set. Called with mu held, which it releases while
// the request runs.
func (s *cachedKeySet) refresh(ctx context.Context) {
	done := make(chan struct{})
	s.fetching = done
	s.mu.Unlock()
	// Everyone uses the result, so this caller hanging up must not end it; the
	// client's timeout bounds it.
	keys, kids, err := s.fetch(context.WithoutCancel(ctx))
	s.mu.Lock()
	s.fetching = nil
	close(done)
	if err != nil {
		// The keys already loaded stay: an IdP outage must not log everyone out.
		s.failedAt = time.Now()
		logger.From(ctx).Warn("jwks refresh failed", "error", err)
		return
	}
	s.keys, s.kids, s.loadedAt, s.failedAt = keys, kids, time.Now(), time.Time{}
}

// fetch reads the JWKS and returns its signing keys and their ids.
func (s *cachedKeySet) fetch(ctx context.Context) (*oidc.StaticKeySet, map[string]bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.uri, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("build jwks request: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch jwks: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("fetch jwks: status %d", resp.StatusCode)
	}
	var set jose.JSONWebKeySet
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJWKSBytes)).Decode(&set); err != nil {
		return nil, nil, fmt.Errorf("decode jwks: %w", err)
	}
	var pub []crypto.PublicKey
	kids := map[string]bool{}
	for _, k := range set.Keys {
		if k.Use == "enc" || !k.IsPublic() {
			continue
		}
		pub = append(pub, k.Key)
		kids[k.KeyID] = true
	}
	if len(pub) == 0 {
		return nil, nil, errors.New("jwks has no signing keys")
	}
	return &oidc.StaticKeySet{PublicKeys: pub}, kids, nil
}

// keyID reads the kid from a compact JWS header, "" when absent or unparsable
// (the signature check that follows rejects the unparsable ones).
func keyID(jwt string) string {
	sig, err := jose.ParseSignedCompact(jwt, []jose.SignatureAlgorithm{jose.RS256, jose.ES384})
	if err != nil || len(sig.Signatures) == 0 {
		return ""
	}
	return sig.Signatures[0].Header.KeyID
}
