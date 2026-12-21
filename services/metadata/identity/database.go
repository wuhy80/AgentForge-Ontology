package identity

import (
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/internal/sqlbind"
)

type databaseDialect struct{ postgres bool }

// NewDatabaseStore selects the dialect from the verified engine.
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
	return sqlbind.PostgreSQL(query)
}
