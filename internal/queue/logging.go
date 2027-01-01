package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/uxname/liteend-go/internal/logger"
)

const requestIDKey = "request_id"

// jobContext carries the request id from the request that enqueued a job to
// every line the job logs: it is written to the job's metadata on insert and
// read back on work. It also writes the job access log.
type jobContext struct {
	river.MiddlewareDefaults
	log *slog.Logger
}

// InsertMany adds the request id, if there is one, to each job's metadata.
func (m *jobContext) InsertMany(
	ctx context.Context, params []*rivertype.JobInsertParams,
	next func(context.Context) ([]*rivertype.JobInsertResult, error),
) ([]*rivertype.JobInsertResult, error) {
	if id := chimw.GetReqID(ctx); id != "" {
		for _, p := range params {
			meta := map[string]any{}
			if len(p.Metadata) > 0 {
				if err := json.Unmarshal(p.Metadata, &meta); err != nil {
					return nil, fmt.Errorf("job metadata: %w", err)
				}
			}
			meta[requestIDKey] = id
			raw, err := json.Marshal(meta)
			if err != nil {
				return nil, fmt.Errorf("job metadata: %w", err)
			}
			p.Metadata = raw
		}
	}
	return next(ctx)
}

// Work stores a job-scoped logger in ctx and logs the job's start and outcome.
// A failed job logs at Error so `level=ERROR` selects it, matching the HTTP side.
func (m *jobContext) Work(ctx context.Context, job *rivertype.JobRow, next func(context.Context) error) error {
	// Under chi's key too, so a call to an external service, or a job enqueued
	// from this one, carries the id on.
	if id := requestID(job); id != "" {
		ctx = context.WithValue(ctx, chimw.RequestIDKey, id)
	}
	log := jobLogger(m.log, job)
	ctx = logger.Into(ctx, log)
	start := time.Now()
	log.LogAttrs(ctx, slog.LevelInfo, "job_started")
	ok := false
	// Deferred, so a panicking job gets its line too; River recovers the panic.
	defer func() {
		level := slog.LevelInfo
		if !ok {
			level = slog.LevelError
		}
		log.LogAttrs(ctx, level, "job_finished",
			slog.Int64("duration_ms", time.Since(start).Milliseconds()), slog.Bool("ok", ok))
	}()
	err := next(ctx)
	ok = err == nil
	return err
}

// jobLogger adds the job's kind, id and enqueueing request to log.
func jobLogger(log *slog.Logger, job *rivertype.JobRow) *slog.Logger {
	log = log.With(slog.String("type", job.Kind), slog.Int64("job_id", job.ID))
	if id := requestID(job); id != "" {
		log = log.With(slog.String(requestIDKey, id))
	}
	return log
}

// requestID is the id of the request that enqueued the job, if one did.
func requestID(job *rivertype.JobRow) string {
	var meta struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(job.Metadata, &meta) != nil {
		return ""
	}
	return meta.RequestID
}

// errorHandler logs every failed attempt at Error; River itself logs it at Info.
type errorHandler struct{ log *slog.Logger }

func (h *errorHandler) HandleError(ctx context.Context, job *rivertype.JobRow, err error) *river.ErrorHandlerResult {
	jobLogger(h.log, job).LogAttrs(ctx, slog.LevelError, "job_failed",
		slog.Int("attempt", job.Attempt), slog.Int("max_attempts", job.MaxAttempts),
		slog.String("error", err.Error()))
	return nil
}

func (h *errorHandler) HandlePanic(
	ctx context.Context, job *rivertype.JobRow, panicVal any, trace string,
) *river.ErrorHandlerResult {
	jobLogger(h.log, job).LogAttrs(ctx, slog.LevelError, "job_panic",
		slog.Int("attempt", job.Attempt), slog.Int("max_attempts", job.MaxAttempts),
		slog.Any("panic", panicVal), slog.String("stack", trace))
	return nil
}
