package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/config"
)

// hungRedis accepts connections and never answers.
func hungRedis(t *testing.T) *redis.Client {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return redis.NewClient(&redis.Options{Addr: l.Addr().String(), ContextTimeoutEnabled: true})
}

func TestRouter_HungRedisDelaysNoProbeAndBarelyARequest(t *testing.T) {
	t.Parallel()
	s := New(&config.Config{Env: "test"}, slog.New(slog.DiscardHandler), hungRedis(t))
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	for path, limit := range map[string]time.Duration{"/livez": 100 * time.Millisecond, "/readyz": 100 * time.Millisecond, "/graphql": 2 * time.Second} {
		s.Router().Get(path, ok)
		rec, start := httptest.NewRecorder(), time.Now()
		s.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Less(t, time.Since(start), limit, path)
	}
}
