// Package sqlbind handles parameter markers in Metadata-owned SQL.
package sqlbind

import (
	"strconv"
	"strings"
)

// PostgreSQL numbers the value markers in fixed SQL statements.
// These statements must not use '?' in literals, comments or operators.
func PostgreSQL(query string) string {
	var out strings.Builder
	for i := 1; ; i++ {
		before, rest, ok := strings.Cut(query, "?")
		out.WriteString(before)
		if !ok {
			return out.String()
		}
		out.WriteByte('$')
		out.WriteString(strconv.Itoa(i))
		query = rest
	}
}
