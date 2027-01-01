// Package logger builds the application's structured slog logger.
package logger

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

// sensitiveKeys are redacted from log attributes.
var sensitiveKeys = map[string]struct{}{ //nolint:gochecknoglobals // static redaction allowlist
	"password":      {},
	"token":         {},
	"secret":        {},
	"authorization": {},
	"credentials":   {},
	"cookie":        {},
	"sig":           {},
	"search":        {}, // free text about people: a list's search variable
}

// Redacted is the placeholder substituted for sensitive values in logs.
const Redacted = "[REDACTED]"

// maxClientText is Clip's length, for a string known to be the client's.
const maxClientText = 512

// maxText bounds the message and every attribute that is a string or an error: an
// error often quotes the client's input (a multipart header, a bad value), and the
// place that logs it cannot know. Text inside a map, slice or struct is not
// bounded: whoever logs one of those bounds it (see graph's loggableVariables).
const maxText = 4 << 10

// Clip cuts a string the client chose (a path, an operation name) to a length
// fit for a log line: written whole, a few large requests push the kept log
// history out.
func Clip(s string) string {
	if len(s) > maxClientText {
		return s[:maxClientText]
	}
	return s
}

// SensitiveKey reports whether a key should have its value redacted (case-insensitive).
func SensitiveKey(key string) bool {
	_, ok := sensitiveKeys[strings.ToLower(key)]
	return ok
}

// RedactValue returns v with every value under a sensitive key replaced by
// Redacted, descending recursively into nested maps and slices. The input is not
// mutated. This is the single source of truth for structured redaction, shared
// by the slog handler and the GraphQL operation logger.
func RedactValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, vv := range val {
			if SensitiveKey(k) {
				out[k] = Redacted
				continue
			}
			out[k] = RedactValue(vv)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, vv := range val {
			out[i] = RedactValue(vv)
		}
		return out
	default:
		return v
	}
}

// New returns a JSON slog.Logger at the given level. Attribute keys matching
// sensitiveKeys are redacted. The level arrives already parsed: config reads
// LOG_LEVEL straight into a slog.Level, so there is no second parser to keep in
// step with slog's own.
func New(level slog.Level) *slog.Logger { return NewTo(os.Stdout, level) }

// NewTo is New with another destination.
func NewTo(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: sanitize}))
}

// sanitize is the last word on every attribute: secrets are redacted and long
// text is cut.
func sanitize(_ []string, a slog.Attr) slog.Attr {
	if SensitiveKey(a.Key) {
		return slog.String(a.Key, Redacted)
	}
	if a.Key == "stack" { // our own text, useless when cut
		return a
	}
	if a.Value.Kind() == slog.KindString {
		return slog.String(a.Key, bound(a.Value.String()))
	}
	// Descend into structured values (e.g. slog.Any of a map) so a secret nested
	// under {input:{token:...}} is redacted, not just top-level attribute keys.
	if a.Value.Kind() == slog.KindAny {
		if err, ok := a.Value.Any().(error); ok {
			return slog.String(a.Key, bound(fmt.Sprint(err))) // Sprint survives a typed nil
		}
		if red := RedactValue(a.Value.Any()); red != nil {
			return slog.Any(a.Key, red)
		}
	}
	return a
}

func bound(s string) string {
	if len(s) > maxText {
		return fmt.Sprintf("%s… [%d bytes]", s[:maxText], len(s))
	}
	return s
}
