package identity

import (
	"strconv"
	"strings"

	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

type databaseDialect struct{ postgres bool }

// NewDatabaseStore selects the dialect from the verified engine. For now the
// PostgreSQL handler only serves browser sessions, not business authorization.
func NewDatabaseStore(engine *storage.Engine, opa *platform.OPAAuthorizer, origin string) *Store {
	s := NewStore(engine.DB(), opa, origin)
	s.postgres = engine.Capabilities().Driver == "postgresql"
	return s
}

func (s databaseDialect) pick(mysql, pg string) string {
	if s.postgres {
		return pg
	}
	return mysql
}

// Fixed identity SQL only. Every question mark is a value placeholder.
func (s databaseDialect) bind(query string) string {
	if !s.postgres {
		return query
	}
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
