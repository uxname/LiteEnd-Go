package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/uxname/liteend-go/internal/logger"
)

const (
	// maxLoggedVariables bounds the variables of one operation on its log line.
	maxLoggedVariables = 2 << 10
	// maxLoggedClientErrors bounds the graphql_error lines one operation can make
	// us write for the client's own faults: validation reports every bad field.
	maxLoggedClientErrors = 10

	clientErrorsStat = "loggedClientErrors"
)

// LoggingExtension logs each GraphQL operation: type, name, redacted variables,
// and latency. Implements gqlgen's HandlerExtension/ResponseInterceptor. It logs
// via the request-scoped logger (logger.From(ctx)), so each line inherits the
// request_id and user_id added by the HTTP middleware.
type LoggingExtension struct{}

// ExtensionName identifies the extension to gqlgen.
func (LoggingExtension) ExtensionName() string { return "OperationLogging" }

// Validate is a no-op required by the HandlerExtension interface.
func (LoggingExtension) Validate(graphql.ExecutableSchema) error { return nil }

// MutateOperationParameters gives the operation its count of logged client errors
// (see logClientError). It changes no parameter: this is the first hook that runs
// before validation with the operation context at hand.
func (*LoggingExtension) MutateOperationParameters(ctx context.Context, _ *graphql.RawParams) *gqlerror.Error {
	graphql.GetOperationContext(ctx).Stats.SetExtension(clientErrorsStat, new(atomic.Int32))
	return nil
}

// logClientError reports whether one more client fault of ctx's operation still
// gets a line; the operation's own line carries the full count.
func logClientError(ctx context.Context) bool {
	if !graphql.HasOperationContext(ctx) {
		return true
	}
	n, ok := graphql.GetOperationContext(ctx).Stats.GetExtension(clientErrorsStat).(*atomic.Int32)
	return !ok || n.Add(1) <= maxLoggedClientErrors
}

// InterceptResponse logs the operation once it has been resolved.
func (*LoggingExtension) InterceptResponse(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
	// A body gqlgen could not read has no operation, and GetOperationContext panics.
	if !graphql.HasOperationContext(ctx) {
		return next(ctx)
	}
	start := time.Now()
	oc := graphql.GetOperationContext(ctx)
	resp := next(ctx)
	// Streaming transports (WebSocket, subscriptions) pull the handler until it
	// returns nil to mark end of stream; that is not an operation to log.
	if resp == nil {
		return nil
	}

	opName := oc.OperationName
	if opName == "" {
		opName = "anonymous"
	}
	var opType string
	if oc.Operation != nil {
		opType = string(oc.Operation.Operation)
	}

	logger.From(ctx).LogAttrs(
		ctx, slog.LevelInfo, "graphql_operation",
		slog.String("operation", logger.Clip(opName)),
		slog.String("type", opType),
		slog.Any("variables", loggableVariables(opType, oc.Variables)),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()),
		slog.Int("errors", len(resp.Errors)),
	)
	return resp
}

// loggableVariables decides what (if anything) of an operation's variables is
// safe to log. Mutation inputs routinely carry user-supplied PII (displayName,
// bio, …) and sensitive fields, so their values are dropped entirely; for other
// operations, values are redacted recursively under sensitive keys, and a set too
// large for a log line is replaced by its size.
func loggableVariables(opType string, vars map[string]any) any {
	if vars == nil {
		return nil
	}
	if opType == "mutation" {
		return logger.Redacted
	}
	redacted := logger.RedactValue(vars)
	raw, err := json.Marshal(redacted)
	if err != nil || len(raw) > maxLoggedVariables {
		return fmt.Sprintf("[%d variables, %d bytes]", len(vars), len(raw))
	}
	return redacted
}
