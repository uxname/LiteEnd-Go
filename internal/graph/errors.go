package graph

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"

	"github.com/99designs/gqlgen/graphql"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/vektah/gqlparser/v2/gqlerror"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/config"
	"github.com/uxname/liteend-go/internal/graph/resolver"
	"github.com/uxname/liteend-go/internal/logger"
)

// genericInternalMessage is returned to clients in production in place of raw
// internal error text, which may leak query/connection/schema details.
const genericInternalMessage = "Internal server error"

const codeInternal = "INTERNAL_SERVER_ERROR"

// newErrorPresenter builds the gqlgen error presenter. It maps domain errors to
// a stable code + request id (mirrors the TS error-formatter). In production it
// masks the message of internal (non-auth, non-validation) errors so raw details
// never reach the client; the original message is logged server-side instead.
func newErrorPresenter(isProd bool) graphql.ErrorPresenterFunc {
	return func(ctx context.Context, e error) *gqlerror.Error {
		gqlErr := graphql.DefaultErrorPresenter(ctx, e)
		if gqlErr.Extensions == nil {
			gqlErr.Extensions = map[string]any{}
		}

		requestID := middleware.GetReqID(ctx)
		if requestID == "" {
			requestID = config.FallbackRequestID
		}
		gqlErr.Extensions["requestId"] = requestID

		if bodyErr := unreadableBody(gqlErr.Message); bodyErr != nil {
			gqlErr.Message = bodyErr.Message
			maps.Copy(gqlErr.Extensions, bodyErr.Extensions)
		}

		switch {
		case errors.Is(e, auth.ErrUnauthenticated):
			gqlErr.Extensions["code"] = "UNAUTHENTICATED"
			gqlErr.Extensions["statusCode"] = 401
		case errors.Is(e, auth.ErrUnavailable):
			gqlErr.Extensions["code"] = "SERVICE_UNAVAILABLE"
			gqlErr.Extensions["statusCode"] = 503
		case errors.Is(e, auth.ErrBlocked):
			gqlErr.Extensions["code"] = "ACCOUNT_BLOCKED"
			gqlErr.Extensions["statusCode"] = 403
		case errors.Is(e, auth.ErrForbidden):
			gqlErr.Extensions["code"] = "FORBIDDEN"
			gqlErr.Extensions["statusCode"] = 403
		default:
			if _, ok := gqlErr.Extensions["code"]; !ok {
				gqlErr.Extensions["code"] = codeInternal
				gqlErr.Extensions["statusCode"] = 500
			}
		}

		isInternal := gqlErr.Extensions["code"] == codeInternal

		// Every GraphQL error gets exactly one server-side line, with its ORIGINAL
		// message — before the production masking below throws it away. Client
		// faults (UNAUTHENTICATED, FORBIDDEN, BAD_USER_INPUT, …) log at Warn, ours
		// at Error, mirroring middleware.statusLevel. Without this a wave of 403s
		// or a broken query left no trace at all: GraphQL always answers HTTP 200,
		// so the access log cannot see it either.
		//
		// A client fault quotes the client's text back, so it is clipped, and one
		// operation gets only so many of these lines. The logger bounds the rest.
		level, message := slog.LevelWarn, logger.Clip(gqlErr.Message)
		if isInternal {
			level, message = slog.LevelError, gqlErr.Message
		}
		if isInternal || logClientError(ctx) {
			logger.From(ctx).LogAttrs(ctx, level, "graphql_error",
				slog.String("error", message),
				slog.Any("code", gqlErr.Extensions["code"]),
				slog.String("path", logger.Clip(gqlErr.Path.String())),
				slog.String("request_id", requestID))
		}

		// Mask only genuinely-internal errors in production; client-facing codes
		// (UNAUTHENTICATED, FORBIDDEN, BAD_USER_INPUT, …) carry safe messages.
		if isProd && isInternal {
			gqlErr.Message = genericInternalMessage
		}
		return gqlErr
	}
}

// unreadableBody replaces gqlgen's refusal of a request body, which carries no
// code or type, only a text (transport.POST), with a client error; nil for any
// other message. Nothing of the original goes on, because gqlgen appends the body,
// and that may hold a password.
func unreadableBody(msg string) *gqlerror.Error {
	if strings.HasPrefix(msg, "json request body could not be decoded:") {
		_, body, _ := strings.Cut(msg, " body:")
		return resolver.ClientError(fmt.Sprintf("request body is not a GraphQL request in JSON (%d bytes)", len(body)),
			"BAD_REQUEST", http.StatusBadRequest)
	}
	reason, unread := strings.CutPrefix(msg, "could not read request body: ")
	switch {
	case !unread:
		return nil
	case strings.Contains(reason, "request body too large"): // http.MaxBytesError
		return resolver.ClientError(fmt.Sprintf("request body exceeds %d bytes", config.BodyLimit),
			"PAYLOAD_TOO_LARGE", http.StatusRequestEntityTooLarge)
	default:
		return resolver.ClientError("request body could not be read", "BAD_REQUEST", http.StatusBadRequest)
	}
}
