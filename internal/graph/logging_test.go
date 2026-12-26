package graph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"

	"github.com/uxname/liteend-go/internal/logger"
)

func TestLoggableVariables_MutationDropsValues(t *testing.T) {
	t.Parallel()
	vars := map[string]any{"input": map[string]any{"displayName": "alice", "bio": "PII"}, "token": "t"}
	require.Equal(t, "[REDACTED]", loggableVariables("mutation", vars),
		"mutation variable values must not be logged")
	// Queries still log (redacted) variables.
	require.Equal(t, map[string]any{"input": vars["input"], "token": "[REDACTED]"}, loggableVariables("query", vars))
	require.Nil(t, loggableVariables("query", nil))
}

// What one anonymous request can make us write is bounded: 27 large ones used to
// push the whole kept log history out.
func TestOperationLog_SizeIsNotTheClientsToChoose(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("v", 1<<20)
	name := "op" + strings.Repeat("n", 60<<10)
	fields := make([]string, 300)
	for i := range fields {
		fields[i] = fmt.Sprintf("missing%d%s", i, strings.Repeat("x", 200))
	}
	for label, body := range map[string]any{
		"not a request": big, "wrong type": map[string]any{"query": 1, "x": big},
		"variables":         map[string]any{"query": "query q($a: String!) { echo(text: $a) }", "variables": map[string]any{"a": big}},
		"name":              map[string]any{"query": "query " + name + " { __typename }", "operationName": name},
		"no such operation": map[string]any{"query": "query q { __typename }", "operationName": name},
		"errors":            map[string]any{"query": "{ " + strings.Join(fields, " ") + " }"},
	} {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		logs := &syncBuffer{}
		req := httptest.NewRequest(http.MethodPost, "/graphql", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(logger.Into(req.Context(), logger.NewTo(logs, slog.LevelInfo)))

		prodHandler().ServeHTTP(httptest.NewRecorder(), req)

		require.Contains(t, logs.String(), "graphql_", label)
		require.Less(t, len(logs.String()), 10<<10, label)
	}
}

// A body that is not a request is the client's fault: one Warn line with its size,
// and nothing of the body, which may hold a password.
func TestUnreadableBody_IsAClientErrorAndNotLogged(t *testing.T) {
	t.Parallel()
	const secret = "hunter2"
	limited := chimw.RequestSize(1 << 10)(prodHandler())
	for name, c := range map[string]struct {
		body   string
		status int
		code   string
	}{
		"wrong type":    {`{"query":1,"variables":{"password":"` + secret + `"}}`, 400, "BAD_REQUEST"},
		"secret number": {`{"query":77788899}`, 400, "BAD_REQUEST"},
		"not json":      {`password=` + secret, 400, "BAD_REQUEST"},
		"too large":     {`{"query":"` + secret + strings.Repeat("a", 2<<10) + `"}`, 413, "PAYLOAD_TOO_LARGE"},
	} {
		logs := &syncBuffer{}
		// Without a Content-Length, so the limit is met while reading.
		req := httptest.NewRequest(http.MethodPost, "/graphql", io.MultiReader(strings.NewReader(c.body)))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(logger.Into(req.Context(), logger.NewTo(logs, slog.LevelInfo)))
		rec := httptest.NewRecorder()

		limited.ServeHTTP(rec, req)

		require.Equal(t, c.status, rec.Code, name)
		require.Contains(t, rec.Body.String(), `"code":"`+c.code+`"`, name)
		require.Contains(t, rec.Body.String(), fmt.Sprintf(`"statusCode":%d`, c.status), name)
		require.Equal(t, 1, strings.Count(logs.String(), "\n"), "%s: %s", name, logs.String())
		require.Contains(t, logs.String(), `"level":"WARN"`, name)
		require.NotContains(t, logs.String(), secret, name)
		require.NotContains(t, logs.String(), "77788899", name)
	}
}
