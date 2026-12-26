package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
)

// jwksServer serves a swappable JWKS and counts how often it is fetched.
type jwksServer struct {
	mu      sync.Mutex
	body    []byte
	fetches atomic.Int32
	url     string
}

func newJWKSServer(t *testing.T) *jwksServer {
	t.Helper()
	s := &jwksServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.fetches.Add(1)
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.body)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *jwksServer) serve(t *testing.T, keys ...*signingKey) {
	t.Helper()
	set := jose.JSONWebKeySet{}
	for _, k := range keys {
		set.Keys = append(set.Keys, jose.JSONWebKey{Key: k.priv.Public(), KeyID: k.kid, Algorithm: string(jose.RS256), Use: "sig"})
	}
	body, err := json.Marshal(set)
	require.NoError(t, err)
	s.mu.Lock()
	s.body = body
	s.mu.Unlock()
}

type signingKey struct {
	kid  string
	priv *rsa.PrivateKey
}

func newSigningKey(t *testing.T, kid string) *signingKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return &signingKey{kid: kid, priv: priv}
}

func (k *signingKey) sign(t *testing.T) string {
	t.Helper()
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: k.priv, KeyID: k.kid}}, nil)
	require.NoError(t, err)
	signed, err := signer.Sign([]byte(`{"sub":"u1"}`))
	require.NoError(t, err)
	raw, err := signed.CompactSerialize()
	require.NoError(t, err)
	return raw
}

func testKeySet(url string, minInterval time.Duration) *cachedKeySet {
	return newCachedKeySet(url, &http.Client{Timeout: time.Second}, minInterval)
}

// go-oidc's RemoteKeySet refetches the JWKS for every token whose kid it does
// not know, so anonymous junk tokens became one outbound IdP request each.
func TestCachedKeySet_UnknownKeyIDsDoNotRefetch(t *testing.T) {
	t.Parallel()
	good, foreign := newSigningKey(t, "good"), newSigningKey(t, "attacker")
	srv := newJWKSServer(t)
	srv.serve(t, good)
	ks := testKeySet(srv.url, time.Hour)

	_, err := ks.VerifySignature(t.Context(), good.sign(t))
	require.NoError(t, err)
	for range 20 {
		_, err := ks.VerifySignature(t.Context(), foreign.sign(t))
		require.Error(t, err)
	}

	require.Equal(t, int32(1), srv.fetches.Load(), "one fetch, however many unknown kids")
}

// A bad signature under a known kid is not a reason to refetch at all.
func TestCachedKeySet_BadSignatureWithKnownKeyIDDoesNotRefetch(t *testing.T) {
	t.Parallel()
	good := newSigningKey(t, "good")
	impostor := &signingKey{kid: "good", priv: newSigningKey(t, "x").priv}
	srv := newJWKSServer(t)
	srv.serve(t, good)
	ks := testKeySet(srv.url, 0)

	_, err := ks.VerifySignature(t.Context(), good.sign(t))
	require.NoError(t, err)
	_, err = ks.VerifySignature(t.Context(), impostor.sign(t))
	require.Error(t, err)

	require.Equal(t, int32(1), srv.fetches.Load())
}

// A genuine key rotation is still picked up once the interval has passed.
func TestCachedKeySet_PicksUpRotatedKeyAfterInterval(t *testing.T) {
	t.Parallel()
	oldKey, newKey := newSigningKey(t, "old"), newSigningKey(t, "new")
	srv := newJWKSServer(t)
	srv.serve(t, oldKey)
	ks := testKeySet(srv.url, 50*time.Millisecond)
	_, err := ks.VerifySignature(t.Context(), oldKey.sign(t))
	require.NoError(t, err)

	srv.serve(t, newKey)
	time.Sleep(60 * time.Millisecond)
	_, err = ks.VerifySignature(t.Context(), newKey.sign(t))

	require.NoError(t, err)
	require.Equal(t, int32(2), srv.fetches.Load())
}

// With the IdP down from boot there are no keys yet, and every bearer used to
// trigger its own fetch. Retries back off even before the first load.
func TestCachedKeySet_BacksOffBeforeTheFirstLoad(t *testing.T) {
	t.Parallel()
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	ks := testKeySet(srv.URL, time.Hour)
	token := newSigningKey(t, "k").sign(t)

	for range 20 {
		_, err := ks.VerifySignature(t.Context(), token)
		require.Error(t, err)
	}

	require.Equal(t, int32(1), fetches.Load())
}

// A key the IdP has removed (rotated out, or revoked after a leak) must stop
// verifying, even while tokens keep naming its kid.
func TestCachedKeySet_DropsARemovedKeyAfterMaxAge(t *testing.T) {
	t.Parallel()
	oldKey, newKey := newSigningKey(t, "old"), newSigningKey(t, "new")
	srv := newJWKSServer(t)
	srv.serve(t, oldKey)
	ks := testKeySet(srv.url, time.Hour)
	ks.maxAge, ks.retryEvery = 50*time.Millisecond, 10*time.Millisecond
	_, err := ks.VerifySignature(t.Context(), oldKey.sign(t))
	require.NoError(t, err)

	srv.serve(t, newKey)
	time.Sleep(60 * time.Millisecond)
	_, err = ks.VerifySignature(t.Context(), oldKey.sign(t))

	require.Error(t, err)
}

// The token that arrives while another one's refetch is in flight must not be
// checked against the outdated set: two at once would let a removed key in.
func TestCachedKeySet_RemovedKeyIsRefusedWhileTheRefetchIsInFlight(t *testing.T) {
	t.Parallel()
	oldKey, newKey := newSigningKey(t, "old"), newSigningKey(t, "new")
	srv := newJWKSServer(t)
	srv.serve(t, oldKey)
	ks := testKeySet(srv.url, time.Hour)
	token := oldKey.sign(t)
	_, err := ks.VerifySignature(t.Context(), token)
	require.NoError(t, err)
	srv.serve(t, newKey)
	long := time.Now().Add(-time.Hour)
	ks.loadedAt, ks.fetchedAt = long, long

	srv.mu.Lock() // holds the IdP's answer back until every token has arrived
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := ks.VerifySignature(t.Context(), token)
			assert.Error(t, err)
		})
	}
	time.Sleep(100 * time.Millisecond)
	srv.mu.Unlock()
	wg.Wait()
}

// hangingJWKS never answers until the test ends.
func hangingJWKS(t *testing.T) string {
	t.Helper()
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(stop); srv.Close() })
	return srv.URL
}

func TestCachedKeySet_HungIdPDoesNotQueueKnownKeys(t *testing.T) {
	t.Parallel()
	good := newSigningKey(t, "good")
	srv := newJWKSServer(t)
	srv.serve(t, good)
	ks := testKeySet(srv.url, time.Hour)
	token := good.sign(t)
	_, err := ks.VerifySignature(t.Context(), token)
	require.NoError(t, err)
	ks.uri, ks.loadedAt, ks.fetchedAt = hangingJWKS(t), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)

	start := time.Now()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := ks.VerifySignature(t.Context(), token)
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	require.Less(t, time.Since(start), 1500*time.Millisecond, "one client timeout, not eight")

	// The IdP is known to be down now: while one token retries, the rest go on.
	wg.Go(func() { _, _ = ks.VerifySignature(t.Context(), token) })
	time.Sleep(50 * time.Millisecond)
	start = time.Now()
	_, err = ks.VerifySignature(t.Context(), token)
	require.NoError(t, err)
	require.Less(t, time.Since(start), 500*time.Millisecond)
	wg.Wait()
}

func TestCachedKeySet_CallerHangingUpDoesNotLoseTheFetch(t *testing.T) {
	t.Parallel()
	oldKey, newKey := newSigningKey(t, "old"), newSigningKey(t, "new")
	srv := newJWKSServer(t)
	srv.serve(t, oldKey)
	ks := testKeySet(srv.url, time.Hour)
	_, err := ks.VerifySignature(t.Context(), oldKey.sign(t))
	require.NoError(t, err)
	srv.serve(t, newKey)
	ks.fetchedAt = time.Now().Add(-2 * time.Hour)
	gone, cancel := context.WithCancel(t.Context())
	cancel()

	_, _ = ks.VerifySignature(gone, newKey.sign(t))
	_, err = ks.VerifySignature(t.Context(), newKey.sign(t))

	require.NoError(t, err)
}

// An outage is 503 (retry); 401 makes a client sign the user out.
func TestRequireAuth_OutageIs503(t *testing.T) {
	t.Parallel()
	key := newSigningKey(t, "k")
	srv := newJWKSServer(t)
	srv.serve(t, key)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key.priv, KeyID: "k"}}, nil)
	require.NoError(t, err)
	signed, err := signer.Sign([]byte(`{"iss":"i","aud":"a","sub":"u","exp":9999999999}`))
	require.NoError(t, err)
	token, err := signed.CompactSerialize()
	require.NoError(t, err)

	for name, c := range map[string]struct {
		jwks     string
		profiles Profiles
	}{
		"idp down": {"http://127.0.0.1:1/jwks", fakeProfiles{}},
		"db down":  {srv.url, dbDownProfiles{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mw := NewMiddleware(NewVerifier(&config.Config{OIDCIssuer: "i", OIDCAudience: "a", OIDCJWKSURI: c.jwks}), c.profiles, false)
			req := httptest.NewRequest(http.MethodPost, "/upload", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			mw.RequireAuth(http.NotFoundHandler()).ServeHTTP(rec, req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)

			mw.Optional(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, err := Require(r.Context())
				assert.ErrorIs(t, err, ErrUnavailable)
			})).ServeHTTP(httptest.NewRecorder(), req)
		})
	}
}

type dbDownProfiles struct{ fakeProfiles }

func (dbDownProfiles) FindOrCreateBySub(context.Context, string) (sqlc.Profile, error) {
	return sqlc.Profile{}, errors.New("connection refused")
}
