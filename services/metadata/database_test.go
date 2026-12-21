package metadata

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func metadataTestEngine(t *testing.T, driver string) *storage.Engine {
	t.Helper()
	key := "METADATA_TEST_DSN"
	registry := storage.NewRegistry()
	if driver == "postgresql" {
		key = "METADATA_POSTGRES_RUNTIME_TEST_DSN"
		if err := postgresql.Register(registry); err != nil {
			t.Fatal(err)
		}
	}
	dsn := os.Getenv(key)
	if dsn == "" {
		t.Skip("set " + key + " for isolated Metadata module tests")
	}
	e, err := registry.Open(t.Context(), storage.Config{Driver: driver, DSN: dsn, MaxOpen: 8, MaxIdle: 2})
	if err != nil {
		t.Fatal("open isolated Metadata module database")
	}
	t.Cleanup(func() { e.Close() })
	// PostgreSQL is initialized in the Docker fixture via cmd/server -migrate.
	if driver == "mysql" {
		migrations := append(append([]storage.Migration{}, Migrations...), identity.Migrations...)
		if err := storage.Migrate(t.Context(), e.DB(), "metadata", migrations); err != nil {
			t.Fatal("migrate isolated Metadata database")
		}
	}
	return e
}

// Short forms for fixture setup and post-test cleanup, including after the
// testing context has been canceled.
func (q metadataSQL) Exec(query string, args ...any) (sql.Result, error) {
	return q.ExecContext(context.Background(), query, args...)
}
func (q metadataSQL) QueryRow(query string, args ...any) *sql.Row {
	return q.QueryRowContext(context.Background(), query, args...)
}

// Only generated fixture names and fixed event types may be used in test DDL.
// PostgreSQL NOT VALID leaves existing events untouched during recovery.
func failDefinitionAudit(t *testing.T, db *metadataDB, tenant, objectID, event string) func() {
	t.Helper()
	safe := regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
	if !safe.MatchString(tenant) || len(objectID) != 36 || strings.Trim(objectID, "0123456789abcdef-") != "" || event != "" && !safe.MatchString(event) {
		t.Fatal("invalid audit fixture")
	}
	name := "definition_audit_" + strings.ReplaceAll(c.NewID(), "-", "")
	prefix := db.pick("NEW.", "")
	condition := fmt.Sprintf("%stenant_id='%s' AND %sobject_id='%s'", prefix, tenant, prefix, objectID)
	if event != "" {
		condition += " AND " + prefix + "event_type='" + event + "'"
	}
	var create, drop string
	if db.postgres {
		create = fmt.Sprintf("ALTER TABLE public.af_meta_outbox ADD CONSTRAINT %s CHECK (NOT (%s)) NOT VALID", name, condition)
		drop = "ALTER TABLE public.af_meta_outbox DROP CONSTRAINT " + name
	} else {
		create = fmt.Sprintf("CREATE TRIGGER %s BEFORE INSERT ON af_meta_outbox FOR EACH ROW BEGIN IF %s THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture audit failure'; END IF; END", name, condition)
		drop = "DROP TRIGGER " + name
	}
	if _, err := db.Exec(create); err != nil {
		t.Fatalf("install outbox audit fault: %T", err)
	}
	removed := false
	t.Cleanup(func() {
		if !removed {
			if _, err := db.Exec(drop); err != nil {
				t.Errorf("clean up outbox audit fault: %T", err)
			}
		}
	})
	return func() {
		t.Helper()
		if _, err := db.Exec(drop); err != nil {
			t.Fatalf("remove outbox audit fault before recovery: %T", err)
		}
		removed = true
	}
}
