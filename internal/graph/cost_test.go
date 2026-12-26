package graph

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// fragmentChain doubles the work at each level: every fragment spreads the next twice.
func fragmentChain(levels int, leaf string) string {
	var b strings.Builder
	b.WriteString("{...f0 ...f0}")
	for i := range levels {
		fmt.Fprintf(&b, " fragment f%d on Query{...f%d ...f%d}", i, i+1, i+1)
	}
	fmt.Fprintf(&b, " fragment f%d on Query{%s}", levels, leaf)
	return b.String()
}

func TestHandler_ExponentialFragmentChainRejectedFast(t *testing.T) {
	t.Parallel()
	for _, leaf := range []string{"__typename", "...f0", "...missing"} {
		start := time.Now()
		rec := postGraphQL(t, prodHandler(), fragmentChain(24, leaf))
		require.Contains(t, rec.Body.String(), "errors", leaf)
		require.Less(t, time.Since(start), 500*time.Millisecond, leaf)
	}
}

func TestCountFields_CountsAFragmentPerSpread(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]int{
		"{me{id}}": 2,
		"{me{...p}} fragment p on Profile{id bio}":              3,
		"{a:me{...p} b:me{...p}} fragment p on Profile{id bio}": 6,
		"{me{id}} fragment unused on Profile{id bio}":           4,
		"{me{...p}} fragment p on Profile{id ...p}":             2,
	} {
		doc, err := parser.ParseQuery(&ast.Source{Input: query})
		require.NoError(t, err)
		require.Equal(t, want, countFields(doc, 100), query)
	}
}
