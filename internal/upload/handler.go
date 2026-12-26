package upload

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/clientip"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/httperr"
	"github.com/uxname/liteend-go/internal/logger"
)

// Quota spends one event of a named per-user budget (redis.Limiter).
type Quota interface {
	Allow(ctx context.Context, key string) (allowed bool, retryAfter time.Duration)
}

// Handler exposes the upload HTTP endpoint.
type Handler struct {
	svc   *Service
	quota Quota

	mu     sync.Mutex
	active map[int32]int // uploads being buffered, by user; no zero entries
	total  int
}

// NewHandler builds an upload Handler. quota bounds how many files each user
// may store per period (nil: unlimited).
func NewHandler(svc *Service, quota Quota) *Handler {
	return &Handler{svc: svc, quota: quota, active: map[int32]int{}}
}

// Register mounts the routes. requireAuth wraps POST /upload. Stored files are
// served by the object store itself, so this app exposes no download route.
func (h *Handler) Register(r chi.Router, requireAuth func(http.Handler) http.Handler) {
	r.With(requireAuth).Post("/upload", h.upload)
}

func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(r.Context(), w, http.StatusBadRequest, "Request is not multipart", err)
		return
	}

	// The route is mounted behind requireAuth, so a request without a user is a
	// wiring mistake rather than an anonymous caller — and one that would store
	// files nobody owns, which OwnedBy then refuses forever.
	user, err := auth.Require(r.Context())
	if err != nil {
		writeErr(r.Context(), w, http.StatusUnauthorized, "Not authenticated", err)
		return
	}
	if code := h.acquire(user.ID); code != 0 {
		writeErr(r.Context(), w, code, "Too many uploads in progress, try again", nil)
		return
	}
	defer h.release(user.ID)
	// The server-wide timeouts fit an API call, not a photo on a slow connection.
	rc := http.NewResponseController(w)
	now := time.Now()
	if err := errors.Join(
		rc.SetReadDeadline(now.Add(config.FileUploadTimeout)),
		rc.SetWriteDeadline(now.Add(2*config.FileUploadTimeout)),
	); err != nil {
		logger.From(r.Context()).Warn("upload deadline not extended", "error", err)
	}
	ip := clientip.ClientIP(r)
	saved, failed := h.readFiles(w, r, mr, "rl:upload:"+strconv.Itoa(int(user.ID)))
	if failed {
		return
	}

	if len(saved) == 0 {
		writeErr(r.Context(), w, http.StatusBadRequest, "No valid files uploaded", nil)
		return
	}

	if err := h.svc.SaveMetadata(r.Context(), saved, ip, user.ID); err != nil {
		// Nothing to roll back here: SaveMetadata commits per file and has already
		// undone the one it failed on. Files it committed before that stay stored
		// and recorded, and the client is still told the batch failed — so a retry
		// costs a duplicate object, never a broken one. A batch abandoned earlier
		// never reached the object store (ProcessFile only buffers), so the failure
		// paths above have nothing to clean up either.
		writeErr(r.Context(), w, http.StatusInternalServerError, "Failed to save metadata", err)
		return
	}

	body, err := json.Marshal(saved)
	if err != nil {
		writeErr(r.Context(), w, http.StatusInternalServerError, "Failed to encode response", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(body)
}

// acquire takes one of the replica's upload slots for the user and returns 0, or
// the status to refuse with: 429 past the user's own share, 503 when all are taken.
func (h *Handler) acquire(userID int32) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.active[userID] >= config.UploadMaxConcurrentPerUser:
		return http.StatusTooManyRequests
	case h.total >= config.UploadMaxConcurrent:
		return http.StatusServiceUnavailable
	}
	h.active[userID]++
	h.total++
	return 0
}

func (h *Handler) release(userID int32) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.total--
	if h.active[userID]--; h.active[userID] == 0 {
		delete(h.active, userID)
	}
}

// readFiles validates every file part of the body, spending one event of
// quotaKey per file. It has answered the client when failed is true.
func (h *Handler) readFiles(
	w http.ResponseWriter, r *http.Request, mr *multipart.Reader, quotaKey string,
) (saved []*SavedFile, failed bool) {
	saved = make([]*SavedFile, 0, config.UploadMaxFiles)
	fileCount := 0
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return saved, false
		}
		if err != nil {
			writeErr(r.Context(), w, http.StatusBadRequest, "Malformed multipart body", err)
			return nil, true
		}
		if part.FileName() == "" {
			continue // not a file part
		}

		fileCount++
		if fileCount > config.UploadMaxFiles {
			writeErr(r.Context(), w, http.StatusBadRequest, "Too many files", nil)
			return nil, true
		}

		// Every file spends from its owner's quota, so one account cannot fill
		// the shared bucket at the rate limiter's pace. A batch that runs out
		// stores nothing: files are only committed after the loop.
		if h.quota != nil {
			if allowed, _ := h.quota.Allow(r.Context(), quotaKey); !allowed {
				writeErr(r.Context(), w, http.StatusTooManyRequests, "Upload quota exceeded", nil)
				return nil, true
			}
		}

		f, err := h.svc.ProcessFile(part.FileName(), part.Header.Get("Content-Type"), part)
		switch {
		case errors.Is(err, ErrDisallowedMime):
			continue // skip non-image parts
		case errors.Is(err, ErrFileTooLarge):
			writeErr(r.Context(), w, http.StatusBadRequest, "File too large", err)
			return nil, true
		case err != nil:
			writeErr(r.Context(), w, http.StatusBadRequest, "Failed to process file", err)
			return nil, true
		}
		saved = append(saved, f)
	}
}

// writeErr answers the client and records why on the way out. The client-facing
// message is deliberately vague — this is a public endpoint taking user input —
// so without this line a 500 here left nothing behind but a status code. Server
// faults log at Error, rejected input at Warn, matching middleware.statusLevel.
func writeErr(ctx context.Context, w http.ResponseWriter, code int, msg string, cause error) {
	level := slog.LevelWarn
	if code >= http.StatusInternalServerError {
		level = slog.LevelError
	}
	attrs := []slog.Attr{slog.Int("status", code), slog.String("reason", msg)}
	if cause != nil {
		attrs = append(attrs, slog.String("error", cause.Error()))
	}
	logger.From(ctx).LogAttrs(ctx, level, "upload_error", attrs...)
	httperr.Write(w, code, msg)
}
