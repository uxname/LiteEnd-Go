package upload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/logger"
	appmw "github.com/uxname/liteend-go/internal/middleware"
)

// captureWriteErr runs writeErr with a capturing logger and returns the line.
func captureWriteErr(t *testing.T, code int, msg string, cause error) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	ctx := logger.Into(context.Background(), slog.New(slog.NewJSONHandler(&buf, nil)))

	rec := httptest.NewRecorder()
	writeErr(ctx, rec, code, msg, cause)
	require.Equal(t, code, rec.Code)

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	return line
}

// The client-facing message is deliberately vague, so the reason has to reach
// the log — a 500 here used to leave nothing but a status code.
func TestWriteErr_ServerFaultLogsTheCause(t *testing.T) {
	t.Parallel()
	line := captureWriteErr(t, http.StatusInternalServerError, "Failed to save metadata",
		errors.New("connection refused"))

	require.Equal(t, "upload_error", line["msg"])
	require.Equal(t, slog.LevelError.String(), line["level"])
	require.Equal(t, "Failed to save metadata", line["reason"])
	require.Equal(t, "connection refused", line["error"])
}

// Rejected input is the caller's fault, not ours: Warn, and there may be no
// underlying error at all.
func TestWriteErr_RejectedInputWarnsWithoutACause(t *testing.T) {
	t.Parallel()
	line := captureWriteErr(t, http.StatusBadRequest, "Too many files", nil)

	require.Equal(t, slog.LevelWarn.String(), line["level"])
	require.Equal(t, "Too many files", line["reason"])
	require.NotContains(t, line, "error")
}

// ipCapturingWriter records the uploader_ip a committed batch is stored with.
type ipCapturingWriter struct {
	storedUploads
	ip    string
	owner *int32
}

func (w *ipCapturingWriter) CreateUpload(_ context.Context, arg sqlc.CreateUploadParams) (sqlc.Upload, error) {
	w.ip = arg.UploaderIp
	w.owner = arg.UploaderProfileID
	return w.remember(arg, 1), nil
}

// pngUpload builds a single-file multipart body the handler will accept.
func pngUpload(t *testing.T) (body *bytes.Buffer, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="pic.png"`)
	h.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(h)
	require.NoError(t, err)
	_, err = part.Write([]byte(pngMagic + "data"))
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	return &buf, mw.FormDataContentType()
}

// quotaOf allows the first n files and records the keys charged.
type quotaOf struct {
	n    int
	keys []string
}

func (q *quotaOf) Allow(_ context.Context, key string) (bool, time.Duration) {
	q.keys = append(q.keys, key)
	return len(q.keys) <= q.n, time.Hour
}

// twoPNGUpload builds a two-file multipart body.
func twoPNGUpload(t *testing.T) (body *bytes.Buffer, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, name := range []string{"a.png", "b.png"} {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="file"; filename="`+name+`"`)
		h.Set("Content-Type", "image/png")
		part, err := mw.CreatePart(h)
		require.NoError(t, err)
		_, err = part.Write([]byte(pngMagic + "data"))
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())
	return &buf, mw.FormDataContentType()
}

// Every signed-in user used to be able to fill the shared bucket at the rate
// limiter's pace; each file now spends from a per-user quota, and a batch that
// runs out stores nothing.
func TestUpload_PerUserFileQuota(t *testing.T) {
	t.Parallel()
	svc, store := newSvc(t)
	quota := &quotaOf{n: 1}
	body, contentType := twoPNGUpload(t)
	req := httptest.NewRequest(http.MethodPost, "/upload", body)
	req.Header.Set("Content-Type", contentType)
	req = req.WithContext(auth.WithUser(req.Context(), &sqlc.Profile{ID: testOwnerID}))
	rec := httptest.NewRecorder()

	NewHandler(svc, quota).upload(rec, req)

	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Empty(t, store.objects)
	require.Equal(t, "rl:upload:"+strconv.Itoa(int(testOwnerID)), quota.keys[0])
}

// C8: uploader_ip is written from the address the proxy chain vouches for —
// RemoteAddr as middleware.RealIP resolved it against TRUSTED_PROXY_HOPS — and
// never from the raw X-Forwarded-For this handler can read. The handler used to
// take the leftmost entry of that header, so any caller could pick the address
// recorded against its own upload by typing one line.
func TestC8_UploaderIPComesFromTheTrustedSourceNotTheHeader(t *testing.T) {
	t.Parallel()
	const forged = "9.9.9.9"
	cases := []struct {
		name   string
		hops   int
		xff    string
		remote string
		want   string
	}{
		{
			name: "no proxy in front: the forged header is ignored entirely",
			hops: 0, xff: forged, remote: "203.0.113.9:41234", want: "203.0.113.9",
		},
		{
			name: "one proxy: the entry our proxy appended wins over the forged prefix",
			hops: 1, xff: forged + ", 203.0.113.9", remote: "10.0.0.2:5555", want: "203.0.113.9",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			svc, store := newSvc(t)
			writer := &ipCapturingWriter{}
			svc.q = writer

			body, contentType := pngUpload(t)
			req := httptest.NewRequest(http.MethodPost, "/upload", body)
			req.Header.Set("Content-Type", contentType)
			req.Header.Set("X-Forwarded-For", c.xff)
			req.RemoteAddr = c.remote
			// The real route sits behind requireAuth, which is what puts the
			// profile in the context; this test drives the handler directly.
			req = req.WithContext(auth.WithUser(req.Context(), &sqlc.Profile{ID: testOwnerID}))

			rec := httptest.NewRecorder()
			appmw.RealIP(c.hops)(http.HandlerFunc(NewHandler(svc, nil).upload)).ServeHTTP(rec, req)

			require.Equal(t, http.StatusCreated, rec.Code, "the upload itself must succeed")
			require.Len(t, store.objects, 1)
			require.Equal(t, c.want, writer.ip, "uploader_ip must come from the resolved address")
			require.NotEqual(t, forged, writer.ip, "a client-supplied address must never reach the database")
		})
	}
}

func signedIn(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h(w, r.WithContext(auth.WithUser(r.Context(), &sqlc.Profile{ID: testOwnerID})))
	})
}

// A photo on a slow connection outlives the server-wide timeouts; the middleware
// around the handler must let it extend both deadlines.
func TestUpload_SlowBodyOutlivesTheServerTimeouts(t *testing.T) {
	t.Parallel()
	svc, _ := newSvc(t)
	h := appmw.RequestLogger(slog.New(slog.DiscardHandler))(chimw.Compress(5)(signedIn(NewHandler(svc, nil).upload)))
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	body, contentType := pngUpload(t)
	slow := io.MultiReader(io.LimitReader(body, 20), readerFunc(func([]byte) (int, error) {
		time.Sleep(500 * time.Millisecond)
		return 0, io.EOF
	}), body)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, slow)
	require.NoError(t, err)
	req.Header.Set("Content-Type", contentType)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func postPNG(t *testing.T, h http.HandlerFunc) int {
	t.Helper()
	body, contentType := pngUpload(t)
	req := httptest.NewRequest(http.MethodPost, "/upload", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	signedIn(h).ServeHTTP(rec, req)
	return rec.Code
}

func TestUpload_BusyReplicaAnswers503(t *testing.T) {
	t.Parallel()
	svc, _ := newSvc(t)
	h := NewHandler(svc, nil)
	for i := range config.UploadMaxConcurrent {
		require.Zero(t, h.acquire(testOwnerID+1+int32(i)))
	}
	require.Equal(t, http.StatusServiceUnavailable, postPNG(t, h.upload))
	h.release(testOwnerID + 1)
	require.Equal(t, http.StatusCreated, postPNG(t, h.upload))
}

// Slots are held while a body arrives and cost no quota, so one account sending
// headers only must not be able to take them all.
func TestUpload_OneUserCannotTakeEverySlot(t *testing.T) {
	t.Parallel()
	svc, _ := newSvc(t)
	h := NewHandler(svc, nil)
	const hog = testOwnerID + 1
	held := 0
	for range config.UploadMaxConcurrent {
		if h.acquire(hog) == 0 {
			held++
		}
	}
	require.Equal(t, config.UploadMaxConcurrentPerUser, held)
	require.Equal(t, http.StatusTooManyRequests, h.acquire(hog))
	require.Equal(t, http.StatusCreated, postPNG(t, h.upload), "everybody else still uploads")
}

func TestUpload_FinishedUploadsGiveTheirSlotBack(t *testing.T) {
	t.Parallel()
	svc, _ := newSvc(t)
	h := NewHandler(svc, nil)
	for range config.UploadMaxConcurrent + 1 {
		require.Equal(t, http.StatusCreated, postPNG(t, h.upload))
	}
	require.Empty(t, h.active)
}

// A malformed part header is the client's text: 3 MB of it used to be logged.
func TestUpload_MalformedPartHeaderIsNotLoggedWhole(t *testing.T) {
	t.Parallel()
	svc, _ := newSvc(t)
	var logs bytes.Buffer
	req := httptest.NewRequest(http.MethodPost, "/upload",
		strings.NewReader("--x\r\n"+strings.Repeat("a", 1<<20)+"\r\n\r\n--x--\r\n"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	req = req.WithContext(logger.Into(req.Context(), logger.NewTo(&logs, slog.LevelInfo)))
	rec := httptest.NewRecorder()

	signedIn(NewHandler(svc, nil).upload).ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, logs.String(), "upload_error")
	require.Less(t, logs.Len(), 10<<10)
}

func TestUpload_StorageDownIsAServerError(t *testing.T) {
	t.Parallel()
	svc, _ := newSvc(t)
	svc.signer = &fakeSigner{err: errors.New("storage down")}
	body, contentType := pngUpload(t)
	req := httptest.NewRequest(http.MethodPost, "/upload", body)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()

	signedIn(NewHandler(svc, nil).upload).ServeHTTP(rec, req)

	require.Equal(t, http.StatusInternalServerError, rec.Code)
}
