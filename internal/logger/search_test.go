package logger

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A list's search text is usually somebody's name; query variables are logged.
func TestRedactValue_HidesAListSearch(t *testing.T) {
	t.Parallel()
	got := RedactValue(map[string]any{"filter": map[string]any{"search": "Jane Doe", "role": "USER"}})
	require.Equal(t, map[string]any{"filter": map[string]any{"search": Redacted, "role": "USER"}}, got)
}
