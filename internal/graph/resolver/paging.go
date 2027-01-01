package resolver

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/uxname/liteend-go/internal/config"
)

// The building block of every list field: .agents/ARCHITECTURE.md, "A list field".

// limitPage is the size a caller asked for under the argument name, refused outside
// the limits: the complexity limit counts fields, not rows.
func limitPage(name string, n *int) (int32, error) {
	if n == nil {
		return config.PageSizeDefault, nil
	}
	if *n < 1 || *n > config.PageSizeMax {
		return 0, badInput(fmt.Sprintf("%s must be from 1 to %d", name, config.PageSizeMax))
	}
	return int32(*n), nil
}

// pageNumber is the numbered page asked for and how many entries come before it.
func pageNumber(page *int, size int32) (number int, offset int32, err error) {
	number = 1
	if page != nil {
		number = *page
	}
	if number < 1 || number-1 > math.MaxInt32/int(size) {
		return 0, 0, badInput("page is out of range")
	}
	return number, int32(number-1) * size, nil
}

// cursor is an entry's place in one order: the sort key and the id that breaks ties.
type cursor struct {
	Order string `json:"o"`
	Key   string `json:"k"`
	ID    int32  `json:"i"`
}

const maxCursorLen = 4 << 10

func (c cursor) encode() string {
	raw, _ := json.Marshal(c) //nolint:errchkjson // strings and an int cannot fail
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeCursor reads a cursor of the order. It is client input: one from another
// order would skip or repeat rows, and Postgres cannot take a null byte.
func decodeCursor(s, order string) (cursor, error) {
	var c cursor
	bad := badInput("after is not a cursor of this list in this order")
	if len(s) > maxCursorLen {
		return c, bad
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Order != order || strings.ContainsRune(c.Key, 0) {
		return cursor{}, bad
	}
	return c, nil
}

// cutPage drops the extra row that was fetched to learn whether more follow.
func cutPage[T any](rows []T, size int32) ([]T, bool) {
	if len(rows) > int(size) {
		return rows[:size], true
	}
	return rows, false
}
