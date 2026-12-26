package data

import (
	"database/sql"
	"path/filepath"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func sqliteControlsFixture(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "controls.db")+"?_pragma=trusted_schema(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func TestSQLiteWriteControlsAtomic(t *testing.T) {
	ctx := t.Context()
	db := sqliteControlsFixture(t)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := initializeSQLiteWriteControls(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table'").Scan(&count); err != nil || count != 0 {
		t.Fatal("DDL escaped transaction", count, err)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := initializeSQLiteWriteControls(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO af_source_write_identity VALUES(1,'a','sqlite:test',zeroblob(32))"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{
		"DROP TABLE af_source_write_receipts",
		"ALTER TABLE af_source_write_identity ADD COLUMN extra INT",
		"CREATE TRIGGER unexpected AFTER INSERT ON af_source_write_outbox BEGIN SELECT 1; END",
		"CREATE INDEX extra ON af_source_write_gates(schema_id)",
		"CREATE TABLE child(id TEXT REFERENCES AF_SOURCE_WRITE_OUTBOX(id))",
		"CREATE TEMP TABLE af_source_write_identity(id INTEGER)",
	} {
		t.Run(ddl, func(t *testing.T) {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if err := initializeSQLiteWriteControls(ctx, tx); err != nil {
				t.Fatal(err)
			}
			if err := tx.QueryRow("SELECT COUNT(*) FROM af_source_write_identity").Scan(&count); err != nil || count != 1 {
				t.Fatal("initializer lost owner", err)
			}
			if _, err := tx.Exec(ddl); err != nil {
				t.Fatal(err)
			}
			if err := validateSQLiteWriteControls(ctx, tx); err == nil {
				t.Fatal("accepted altered controls")
			}
			if err := initializeSQLiteWriteControls(ctx, tx); err == nil {
				t.Fatal("silently repaired altered controls")
			}
		})
	}
}

func TestSQLiteWriteSnapshot(t *testing.T) {
	db := sqliteControlsFixture(t)
	ctx := t.Context()
	if _, err := db.Exec("CREATE TABLE notes(id INTEGER PRIMARY KEY, label TEXT NOT NULL, score INT) STRICT"); err != nil {
		t.Fatal(err)
	}
	source := c.DataSource{Driver: "sqlite", TenantIsolation: "dedicated"}
	catalog, err := sqliteMappingTable(ctx, db, source, "notes")
	if err != nil {
		t.Fatal(err)
	}
	table := mappedTable{source: source, db: db, namespace: "main", name: "notes", keyColumn: "id", primary: true, exists: true, catalog: catalog, properties: []c.Property{
		{DataType: "text", Required: true, Mapping: &c.PropertyMapping{Column: "label"}},
		{DataType: "int64", Nullable: true, Mapping: &c.PropertyMapping{Column: "score"}},
	}}
	for name, ddl := range map[string]string{
		"valid":    "",
		"inbound":  "CREATE TABLE child(id INTEGER REFERENCES NOTES(id) ON DELETE CASCADE)",
		"outbound": "DROP TABLE notes; CREATE TABLE notes(id INTEGER PRIMARY KEY, label TEXT NOT NULL, score INT REFERENCES other(id)) STRICT",
		"trigger":  "CREATE TRIGGER unexpected AFTER INSERT ON notes BEGIN SELECT 1; END",
		"index":    "CREATE INDEX extra ON notes(label)",
		"partial":  "",
		"key":      "",
		"conflict": "DROP TABLE notes; CREATE TABLE notes(id INTEGER PRIMARY KEY ON CONFLICT IGNORE, label TEXT NOT NULL, score INT) STRICT",
		"changed":  "ALTER TABLE notes ADD COLUMN extra INT",
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if ddl != "" {
				if _, err := tx.Exec(ddl); err != nil {
					t.Fatal(err)
				}
			}
			candidate := table
			switch name {
			case "partial":
				candidate.properties = candidate.properties[:1]
			case "key":
				candidate.properties = append(candidate.properties, c.Property{DataType: "int64", Mapping: &c.PropertyMapping{Column: "id"}})
			}
			err = validateSQLiteWriteSnapshot(ctx, tx, &candidate)
			if (name == "valid") != (err == nil) {
				t.Fatalf("unexpected admission: %v", err)
			}
		})
	}
}
