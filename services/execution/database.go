package execution

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
)

// OpenDatabase only connects. Migrations require an explicit separate call.
func OpenDatabase(ctx context.Context, cfg storage.Config) (*storage.Engine, error) {
	registry := storage.NewRegistry()
	if cfg.Driver == "postgresql" {
		if err := postgresql.Register(registry); err != nil {
			return nil, err
		}
	}
	return registry.Open(ctx, cfg)
}

func MigrateDatabase(ctx context.Context, engine *storage.Engine) error {
	switch engine.Capabilities().Driver {
	case "mysql":
		return storage.Migrate(ctx, engine.DB(), "execution", Migrations)
	case "postgresql":
		return postgresql.Migrate(ctx, engine, "execution", PostgreSQLMigrations)
	default:
		return storage.ErrUnsupportedDriver
	}
}

func NewSQLStore(engine *storage.Engine) *SQLStore {
	return &SQLStore{DB: engine.DB(), postgres: engine.Capabilities().Driver == "postgresql"}
}

func (s *SQLStore) pick(mysql, pg string) string {
	if s.postgres {
		return pg
	}
	return mysql
}

// Only for fixed Execution statements. No user text or question marks in
// literals. Values always remain separate database/sql arguments. Use the
// statement clock even in long transactions, particularly for lease expiry.
var postgresTerms = strings.NewReplacer(
	"record_json::json", postgresqlRecordJSON001,
	"UTC_TIMESTAMP(6)", "statement_timestamp()",
	"UNIX_TIMESTAMP()", "floor(extract(epoch from statement_timestamp()))::bigint",
	"INTERVAL 30 DAY", "INTERVAL '30 days'",
	"INTERVAL 1 DAY", "INTERVAL '1 day'",
	"INTERVAL 1 SECOND", "INTERVAL '1 second'",
	"INTERVAL 30 SECOND", "INTERVAL '30 seconds'",
	"INTERVAL 60 SECOND", "INTERVAL '60 seconds'",
)

func (s *SQLStore) bind(query string) string {
	if !s.postgres {
		return query
	}
	query = postgresTerms.Replace(query)
	var out strings.Builder
	for n := 1; ; n++ {
		head, tail, ok := strings.Cut(query, "?")
		out.WriteString(head)
		if !ok {
			return out.String()
		}
		out.WriteByte('$')
		out.WriteString(strconv.Itoa(n))
		query = tail
	}
}

// Both upserts hold the tenant row until commit, serializing admission
// counts with other workers and the final definition-impact check.
func (s *SQLStore) lockAdmission(ctx context.Context, tx *sql.Tx, tenant string) error {
	_, err := tx.ExecContext(ctx, s.bind("INSERT INTO af_execution_job_admissions (tenant_id) VALUES (?) "+
		s.pick("ON DUPLICATE KEY UPDATE tenant_id=tenant_id", "ON CONFLICT (tenant_id) DO UPDATE SET tenant_id=EXCLUDED.tenant_id")), tenant)
	return err
}

func postgresLockConflict(err error) bool {
	var failure interface{ SQLState() string }
	return errors.As(err, &failure) && failure.SQLState() == "55P03"
}
