package logger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// logLine logs one message through the handler and returns the decoded JSON.
func logLine(t *testing.T, attrs ...any) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	NewTo(&buf, slog.LevelInfo).Info("msg", attrs...)
	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	return line
}

func TestRedactSensitive_TopLevelKeys(t *testing.T) {
	t.Parallel()
	line := logLine(t,
		"user", "alice",
		"password", "hunter2",
		"Authorization", "Bearer xyz",
	)
	require.Equal(t, "alice", line["user"])
	require.Equal(t, Redacted, line["password"])
	require.Equal(t, Redacted, line["Authorization"], "redaction is case-insensitive")
}

func TestRedactSensitive_NestedValues(t *testing.T) {
	t.Parallel()
	line := logLine(t, "input", map[string]any{
		"displayName": "alice",
		"token":       "deadbeef",
		"nested":      map[string]any{"secret": "s3cr3t"},
		"list":        []any{map[string]any{"cookie": "c"}},
	})
	input, ok := line["input"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "alice", input["displayName"])
	require.Equal(t, Redacted, input["token"])

	nested, ok := input["nested"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, Redacted, nested["secret"])

	list, ok := input["list"].([]any)
	require.True(t, ok)
	first, ok := list[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, Redacted, first["cookie"], "sensitive keys inside slices are redacted")
}

func TestRedactSensitive_NilAnyValueSurvives(t *testing.T) {
	t.Parallel()
	line := logLine(t, "payload", nil)
	require.Contains(t, line, "payload")
	require.Nil(t, line["payload"])
}

// Whatever a call site forgets to clip is still bounded: an error may quote a
// 10 MB request body.
func TestLogger_BoundsEveryTextButTheStack(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 60<<10)
	line := logLine(t, "text", long, "error", errors.New(long), "stack", long, "short", errors.New("boom"))

	for _, key := range []string{"text", "error"} {
		require.Less(t, len(fmt.Sprint(line[key])), 5<<10, key)
		require.Contains(t, line[key], "[61440 bytes]", key)
	}
	require.Equal(t, long, line["stack"])
	require.Equal(t, "boom", line["short"])
}

type pointerError struct{ msg string }

func (e *pointerError) Error() string { return e.msg }

// A log line must never be what crashes the request.
func TestLogger_SurvivesATypedNilError(t *testing.T) {
	t.Parallel()
	var e *pointerError
	require.Equal(t, "<nil>", logLine(t, "error", error(e))["error"])
}

func TestClip(t *testing.T) {
	t.Parallel()
	require.Equal(t, "/graphql", Clip("/graphql"))
	require.Len(t, Clip(strings.Repeat("a", 60<<10)), 512)
}

func TestSensitiveKeyAndRedactValue(t *testing.T) {
	t.Parallel()
	require.True(t, SensitiveKey("SECRET"))
	require.False(t, SensitiveKey("username"))

	in := map[string]any{"sig": "abc", "keep": 1}
	out, ok := RedactValue(in).(map[string]any)
	require.True(t, ok)
	require.Equal(t, Redacted, out["sig"])
	require.Equal(t, 1, out["keep"])
	require.Equal(t, "abc", in["sig"], "the input map is not mutated")
	require.Equal(t, 42, RedactValue(42), "non-container values pass through")
}

// New wires the level it is handed into the handler. Parsing LOG_LEVEL is not
// tested here because it is not done here: config reads it into a slog.Level
// (see TestLoad_LogLevel), so this package never sees the raw string.
func TestNew_HonoursTheLevel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	require.True(t, New(slog.LevelDebug).Enabled(ctx, slog.LevelDebug))
	require.False(t, New(slog.LevelWarn).Enabled(ctx, slog.LevelInfo), "below the level is dropped")
	require.True(t, New(slog.LevelWarn).Enabled(ctx, slog.LevelError))
}

func TestContextRoundTrip(t *testing.T) {
	t.Parallel()
	l := New(slog.LevelInfo)
	require.Same(t, l, From(Into(context.Background(), l)))
	require.Same(t, slog.Default(), From(context.Background()), "no logger in ctx falls back to the default")
}
