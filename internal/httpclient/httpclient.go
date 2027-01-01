// Package httpclient calls an external service: JSON over HTTPS to one fixed
// base URL, with a time limit, a response size limit, no redirects, no private
// addresses, and one log line per call without headers, bodies or query values.
// The reasons are in docs/adr/0007; Example shows the whole use.
package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/uxname/liteend-go/internal/logger"
)

const (
	defaultTimeout = 10 * time.Second
	defaultMaxBody = 1 << 20
	maxHeaderBytes = 64 << 10
	maxAttempts    = 3
	retryDelay     = 100 * time.Millisecond // doubles per retry, plus up to as much again
)

// Sentinel errors a caller may branch on.
var (
	ErrBlockedAddress = errors.New("address is not allowed")
	ErrTooLarge       = errors.New("response is too large")
	ErrBadResponse    = errors.New("response is not the expected JSON")
	ErrPath           = errors.New("path must stay under the base URL")
)

// StatusError is a response outside 2xx, redirects included. The response body
// is dropped: it often repeats what was sent.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("unexpected status %d", e.Code) }

// Config describes one external service.
type Config struct {
	Name    string        // names the service in logs and errors
	BaseURL string        // every call stays under it
	Header  http.Header   // sent with every call; the place for the API key
	Timeout time.Duration // of a whole call, retries included; 0 means 10s
	MaxBody int64         // largest response accepted; 0 means 1 MiB
	// TrustedHosts lists the host names of services in your own network. A
	// BaseURL with one of them may use plain http and reach a private or
	// loopback address. Link-local and cloud metadata addresses stay refused.
	TrustedHosts []string
}

// Call is one request to the service.
type Call struct {
	Method string
	Path   string // relative to BaseURL, may carry a query; it is logged without it
	In     any    // sent as JSON unless nil
	Out    any    // the JSON response is decoded into it unless nil
	// IdempotencyKey is sent as Idempotency-Key. It is the only thing that lets
	// a write be retried, so set it only if the service drops repeats by it.
	IdempotencyKey string
}

// Client calls one external service.
type Client struct {
	name    string
	base    *url.URL
	header  http.Header
	http    *http.Client
	timeout time.Duration
	maxBody int64
}

// New validates cfg and returns a client. Its errors never quote BaseURL, which
// may hold a password.
func New(cfg Config) (*Client, error) {
	if cfg.Name == "" {
		return nil, errors.New("httpclient: name is required")
	}
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("httpclient %s: base URL must be scheme://host[:port][/path]", cfg.Name)
	}
	trusted := slices.ContainsFunc(cfg.TrustedHosts, func(h string) bool {
		return strings.EqualFold(h, base.Hostname())
	})
	if base.Scheme != "https" && (base.Scheme != "http" || !trusted) {
		return nil, fmt.Errorf("httpclient %s: https is required unless the host is trusted", cfg.Name)
	}
	c := &Client{
		name: cfg.Name, base: base, header: cfg.Header.Clone(),
		timeout: cfg.Timeout, maxBody: cfg.MaxBody,
		http: &http.Client{
			Transport:     transport(trusted),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	if c.maxBody <= 0 {
		c.maxBody = defaultMaxBody
	}
	return c, nil
}

// transport checks every address it is about to connect to, after name
// resolution, so a name cannot pass a check and then resolve elsewhere (DNS
// rebinding). It takes no proxy from the environment: the check would see the
// proxy's address, not the service's.
func transport(trusted bool) *http.Transport {
	// The transport goes on connecting after a call is cancelled, so the dial and
	// the handshake need limits of their own.
	dialer := &net.Dialer{Timeout: defaultTimeout, Control: func(_, address string, _ syscall.RawConn) error {
		return checkAddress(address, trusted)
	}}
	return &http.Transport{
		DialContext:            dialer.DialContext,
		TLSHandshakeTimeout:    defaultTimeout,
		ForceAttemptHTTP2:      true,
		MaxIdleConnsPerHost:    10,
		IdleConnTimeout:        90 * time.Second,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}
}

// Do performs the call and logs it once. A response outside 2xx is a
// *StatusError.
//
// GET and HEAD, and any call with an IdempotencyKey, are tried up to three
// times on a network error, 502, 503 or 504.
func (c *Client) Do(ctx context.Context, call Call) error {
	start := time.Now()
	ref, status, attempts, err := c.do(ctx, call)

	level := slog.LevelDebug
	attrs := []slog.Attr{
		slog.String("name", c.name),
		slog.String("method", call.Method),
		slog.String("path", logger.Clip(ref)),
		slog.Int("status", status),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()),
		slog.Int("attempts", attempts),
	}
	if err != nil {
		level = slog.LevelWarn
		attrs = append(attrs, slog.Any("error", err))
		err = fmt.Errorf("call %s: %w", c.name, err)
	}
	logger.From(ctx).LogAttrs(ctx, level, "external_call", attrs...)
	return err
}

// do returns the path to log (no query), the last status and the attempts made.
func (c *Client) do(ctx context.Context, call Call) (path string, status, attempts int, err error) {
	target, path, err := c.resolve(call.Path)
	if err != nil {
		return path, 0, 0, err
	}
	var body []byte
	if call.In != nil {
		if body, err = json.Marshal(call.In); err != nil {
			return path, 0, 0, fmt.Errorf("encode request: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	retryable := call.Method == http.MethodGet || call.Method == http.MethodHead || call.IdempotencyKey != ""
	for delay := retryDelay; ; delay *= 2 {
		attempts++
		status, err = c.attempt(ctx, target, body, call)
		if !retryable || attempts == maxAttempts || !transient(status, err) {
			return path, status, attempts, err
		}
		select {
		case <-time.After(delay + rand.N(delay)): //nolint:gosec // jitter, not a secret
		case <-ctx.Done():
			return path, status, attempts, err
		}
	}
}

// resolve puts path under the base URL. The errors quote nothing: a path that
// does not parse may hold anything.
func (c *Client) resolve(path string) (target, logPath string, err error) {
	ref, err := url.Parse(path)
	if err != nil || ref.Scheme != "" || ref.Host != "" || ref.User != nil ||
		slices.Contains(strings.Split(ref.Path, "/"), "..") {
		return "", "", ErrPath
	}
	u := c.base.JoinPath(ref.EscapedPath()) //nolint:gosec // ".." segments are refused above (TestPathCannotLeaveBaseURL)
	u.RawQuery = ref.RawQuery
	return u.String(), ref.Path, nil
}

// transient reports a failure another attempt may not see. Status 0 is a
// network error; our own refusal of an address is not one.
func transient(status int, err error) bool {
	switch status {
	case 0:
		return !errors.Is(err, ErrBlockedAddress)
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		// A 2xx whose body broke off is a network error too.
		var netErr net.Error
		return errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF)
	}
}

func (c *Client) attempt(ctx context.Context, target string, body []byte, call Call) (int, error) {
	req, err := http.NewRequestWithContext(ctx, call.Method, target, bytes.NewReader(body))
	if err != nil {
		return 0, withoutURL(err)
	}
	for k, v := range c.header {
		req.Header[http.CanonicalHeaderKey(k)] = v
	}
	if call.In != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if call.IdempotencyKey != "" {
		req.Header.Set("Idempotency-Key", call.IdempotencyKey)
	}
	if id := chimw.GetReqID(ctx); id != "" {
		req.Header.Set(chimw.RequestIDHeader, id)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, withoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, c.read(resp, call)
}

// read checks the status and decodes the body into call.Out.
func (c *Client) read(resp *http.Response, call Call) error {
	ok := resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
	noBody := call.Method == http.MethodHead || resp.StatusCode == http.StatusNoContent
	if !ok || call.Out == nil || noBody {
		// Read what is small enough to keep the connection; nobody needs it.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, c.maxBody))
		if !ok {
			return &StatusError{Code: resp.StatusCode}
		}
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if int64(len(data)) > c.maxBody {
		return ErrTooLarge
	}
	// The decoder's error can quote a value from the response, so it is dropped.
	if json.Unmarshal(data, call.Out) != nil {
		return ErrBadResponse
	}
	return nil
}

// withoutURL drops the *url.Error wrapper, whose text holds the whole URL,
// query values included.
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return fmt.Errorf("send request: %w", err)
}
