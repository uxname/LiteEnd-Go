package httpclient_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/httpclient"
	"github.com/uxname/liteend-go/internal/logger"
)

// serve starts a test service and a client that trusts it; hits counts requests.
func serve(t *testing.T, cfg httpclient.Config, h http.HandlerFunc) (c *httpclient.Client, hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	cfg.Name, cfg.BaseURL, cfg.TrustedHosts = "svc", srv.URL+cfg.BaseURL, []string{"127.0.0.1"}
	c, err := httpclient.New(cfg)
	require.NoError(t, err)
	return c, hits
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func requireStatus(t *testing.T, err error, code int) {
	t.Helper()
	var se *httpclient.StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, code, se.Code)
}

func get(path string) httpclient.Call { return httpclient.Call{Method: http.MethodGet, Path: path} }

func TestDoSendsAndReadsJSON(t *testing.T) {
	t.Parallel()

	c, _ := serve(t, httpclient.Config{BaseURL: "/v1", Header: http.Header{"Authorization": {"Bearer k"}}},
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{
				"url": r.URL.String(), "auth": r.Header.Get("Authorization"), "body": string(body),
				"type": r.Header.Get("Content-Type"), "id": r.Header.Get("X-Request-Id"),
				"key": r.Header.Get("Idempotency-Key"),
			}))
		})
	ctx := context.WithValue(context.Background(), chimw.RequestIDKey, "req-1")

	var out map[string]string
	err := c.Do(ctx, httpclient.Call{
		Method: http.MethodPost, Path: "/things?a=1", In: map[string]int{"n": 2}, Out: &out, IdempotencyKey: "k-1",
	})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"url": "/v1/things?a=1", "auth": "Bearer k", "body": `{"n":2}`,
		"type": "application/json", "id": "req-1", "key": "k-1",
	}, out)
}

func TestNewRefuses(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]httpclient.Config{
		"no name":                {BaseURL: "https://api.example.com"},
		"no url":                 {Name: "svc"},
		"plain http":             {Name: "svc", BaseURL: "http://api.example.com"},
		"other scheme":           {Name: "svc", BaseURL: "file:///etc/passwd", TrustedHosts: []string{""}},
		"password in url":        {Name: "svc", BaseURL: "https://u:hunter2@api.example.com"},
		"query in url":           {Name: "svc", BaseURL: "https://api.example.com?key=hunter2"},
		"unparsable":             {Name: "svc", BaseURL: "https://hunter2:%zz"},
		"trust is for that host": {Name: "svc", BaseURL: "http://api.example.com", TrustedHosts: []string{"other"}},
	} {
		_, err := httpclient.New(cfg)
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "hunter2", name)
	}
}

func TestPrivateAddressIsRefusedAtConnect(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]

	for name, base := range map[string]string{
		"literal":                   srv.URL,
		"name that resolves inside": "https://localhost" + port,
		"metadata":                  "https://169.254.169.254",
	} {
		c, err := httpclient.New(httpclient.Config{Name: "svc", BaseURL: base})
		require.NoError(t, err, name)
		require.ErrorIs(t, c.Do(context.Background(), get("/")), httpclient.ErrBlockedAddress, name)
	}
	assert.Zero(t, hits.Load())
}

func TestTrustedHostCannotReachMetadata(t *testing.T) {
	t.Parallel()

	c, err := httpclient.New(httpclient.Config{
		Name: "svc", BaseURL: "http://169.254.169.254", TrustedHosts: []string{"169.254.169.254"},
	})
	require.NoError(t, err)
	require.ErrorIs(t, c.Do(context.Background(), get("/")), httpclient.ErrBlockedAddress)
}

func TestRedirectIsNotFollowed(t *testing.T) {
	t.Parallel()

	c, hits := serve(t, httpclient.Config{}, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
	})

	requireStatus(t, c.Do(context.Background(), get("/")), http.StatusTemporaryRedirect)
	assert.Equal(t, int32(1), hits.Load())
}

func TestPathCannotLeaveBaseURL(t *testing.T) {
	t.Parallel()

	c, hits := serve(t, httpclient.Config{BaseURL: "/v1"}, status(http.StatusOK))

	for _, path := range []string{
		"https://evil.example.com/x", "//evil.example.com/x", "mailto:a@b", "../admin", "a/%2e%2e/b", "%zz",
	} {
		require.ErrorIs(t, c.Do(context.Background(), get(path)), httpclient.ErrPath, path)
	}
	assert.Zero(t, hits.Load())
}

func TestResponseSizeLimit(t *testing.T) {
	t.Parallel()

	c, _ := serve(t, httpclient.Config{MaxBody: 10}, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `"`+strings.Repeat("a", len(r.URL.Path))+`"`)
	})
	var out string

	fits := httpclient.Call{Method: http.MethodGet, Path: "/1234567", Out: &out} // 10 bytes
	require.NoError(t, c.Do(context.Background(), fits))
	assert.Equal(t, "aaaaaaaa", out)

	big := httpclient.Call{Method: http.MethodGet, Path: "/123456789", Out: &out}
	require.ErrorIs(t, c.Do(context.Background(), big), httpclient.ErrTooLarge)
	big.Out = nil // nobody reads the answer: the call itself succeeded
	require.NoError(t, c.Do(context.Background(), big))
}

func TestTimeout(t *testing.T) {
	t.Parallel()

	c, _ := serve(t, httpclient.Config{Timeout: 50 * time.Millisecond}, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})

	require.ErrorIs(t, c.Do(context.Background(), get("/")), context.DeadlineExceeded)
}

func TestRetries(t *testing.T) {
	t.Parallel()

	drop := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	for name, tc := range map[string]struct {
		method, key string
		handler     http.HandlerFunc
		attempts    int32
	}{
		"get 503":         {method: http.MethodGet, handler: status(503), attempts: 3},
		"get 502":         {method: http.MethodGet, handler: status(502), attempts: 3},
		"head 504":        {method: http.MethodHead, handler: status(504), attempts: 3},
		"get dropped":     {method: http.MethodGet, handler: drop, attempts: 3},
		"get 500":         {method: http.MethodGet, handler: status(500), attempts: 1},
		"get 429":         {method: http.MethodGet, handler: status(429), attempts: 1},
		"get 404":         {method: http.MethodGet, handler: status(404), attempts: 1},
		"post":            {method: http.MethodPost, handler: status(503), attempts: 1},
		"post dropped":    {method: http.MethodPost, handler: drop, attempts: 1},
		"put":             {method: http.MethodPut, handler: status(503), attempts: 1},
		"patch":           {method: http.MethodPatch, handler: status(503), attempts: 1},
		"delete":          {method: http.MethodDelete, handler: status(503), attempts: 1},
		"post with key":   {method: http.MethodPost, key: "k", handler: status(503), attempts: 3},
		"delete with key": {method: http.MethodDelete, key: "k", handler: status(503), attempts: 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // each retried case sits through the backoff
			c, hits := serve(t, httpclient.Config{}, tc.handler)
			err := c.Do(context.Background(), httpclient.Call{Method: tc.method, Path: "/", IdempotencyKey: tc.key})
			require.Error(t, err)
			assert.Equal(t, tc.attempts, hits.Load())
		})
	}
}

func TestRetrySucceedsAndResendsBody(t *testing.T) {
	t.Parallel()

	var bodies []string
	c, hits := serve(t, httpclient.Config{}, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})

	err := c.Do(context.Background(), httpclient.Call{Method: http.MethodPost, Path: "/", In: 7, IdempotencyKey: "k"})

	require.NoError(t, err)
	assert.Equal(t, int32(2), hits.Load())
	assert.Equal(t, []string{"7", "7"}, bodies)
}

func TestBrokenOffResponseIsRetried(t *testing.T) {
	t.Parallel()

	c, hits := serve(t, httpclient.Config{}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "1")
	})
	var out int

	err := c.Do(context.Background(), httpclient.Call{Method: http.MethodGet, Path: "/", Out: &out})

	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, int32(3), hits.Load())
}

func TestNothingSecretInLogsOrErrors(t *testing.T) {
	t.Parallel()

	const secret = "hunter2"
	var logs bytes.Buffer
	ctx := logger.Into(context.Background(), logger.NewTo(&logs, slog.LevelDebug))
	header := http.Header{"Authorization": {"Bearer " + secret}, "X-Api-Key": {secret}}
	reply := func(code int, body string) *httpclient.Client {
		c, _ := serve(t, httpclient.Config{Header: header}, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, body)
		})
		return c
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	dead, err := httpclient.New(httpclient.Config{
		Name: "svc", BaseURL: closed.URL, TrustedHosts: []string{"127.0.0.1"}, Header: header,
	})
	require.NoError(t, err)

	var n int
	for name, c := range map[string]*httpclient.Client{
		"ok":        reply(200, "1"),
		"status":    reply(400, secret),
		"bad body":  reply(200, `"`+secret+`"`),
		"no server": dead,
	} {
		logs.Reset()
		err := c.Do(ctx, httpclient.Call{
			Method: http.MethodPost, Path: "/things?token=" + secret, In: map[string]string{"v": secret}, Out: &n,
		})
		if err != nil {
			assert.NotContains(t, err.Error(), secret, name)
		}
		assert.NotContains(t, logs.String(), secret, name)
		assert.Equal(t, 1, strings.Count(logs.String(), "\n"), name)
		assert.Contains(t, logs.String(), `"path":"/things"`, name)
		assert.Contains(t, logs.String(), `"name":"svc"`, name)
		if name == "ok" {
			require.NoError(t, err)
			assert.Contains(t, logs.String(), `"level":"DEBUG"`)
		} else {
			require.Error(t, err, name)
			assert.Contains(t, logs.String(), `"level":"WARN"`, name)
		}
	}
}
