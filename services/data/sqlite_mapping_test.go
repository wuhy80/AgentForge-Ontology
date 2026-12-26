package data

import (
	"errors"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestSQLiteMappingCatalog(t *testing.T) {
	db := sqliteReadFixture(t, `
		CREATE TABLE "联系人'表" (编号 INTEGER PRIMARY KEY, 姓名 TEXT NOT NULL DEFAULT '匿名', 次数 INT) STRICT;
		CREATE TABLE same_shape (编号 INTEGER PRIMARY KEY, 姓名 TEXT NOT NULL, 次数 INT) STRICT;
		CREATE TABLE changed (编号 INTEGER PRIMARY KEY, 姓名 TEXT NOT NULL, 次数 INT NOT NULL) STRICT`)
	source := c.DataSource{Driver: "sqlite", Compatibility: &c.SourceCompatibility{Signature: "first"}}
	get := func(name string) c.SourceTable {
		t.Helper()
		catalog, err := sqliteMappingTable(t.Context(), db, source, name)
		if err != nil {
			t.Fatal(err)
		}
		return catalog
	}
	table := get("联系人'表")
	if table.Namespace != "main" || table.Name != "联系人'表" || table.Signature == "" ||
		len(table.Columns) != 3 || len(table.Indexes) != 1 || !table.Indexes[0].Primary ||
		!table.Indexes[0].Unique || len(table.Indexes[0].Columns) != 1 || table.Indexes[0].Columns[0] != "编号" {
		t.Fatalf("invalid catalog: %+v", table)
	}
	id, name, count := table.Columns[0], table.Columns[1], table.Columns[2]
	if !id.PrimaryKey || id.Nullable || id.DataType != "int64" || id.Position != 1 ||
		name.Nullable || name.DataType != "text" || name.Position != 2 || string(name.DefaultValue) != `"'匿名'"` ||
		!count.Nullable || count.DataType != "int64" || count.Position != 3 {
		t.Fatalf("invalid columns: %+v", table.Columns)
	}
	mapped := &mappedTable{source: source, primary: true, exists: true, catalog: table, keyColumn: "编号",
		properties: []c.Property{{DataType: "text", Mapping: &c.PropertyMapping{Column: "姓名"}},
			{DataType: "int64", Nullable: true, Mapping: &c.PropertyMapping{Column: "次数"}}}}
	if err := validateMappedCatalog([]*mappedTable{mapped}); err != nil {
		t.Fatal(err)
	}
	if table.Signature != get("same_shape").Signature || table.Signature == get("changed").Signature {
		t.Fatal("signature did not distinguish structural changes from display metadata")
	}
	source.Compatibility.Signature = "second"
	if table.Signature == get("联系人'表").Signature {
		t.Fatal("signature ignored source version")
	}
}

func TestSQLiteMappingCatalogRejectsUnsupportedTables(t *testing.T) {
	db := sqliteReadFixture(t, `
		CREATE TABLE loose (id INTEGER PRIMARY KEY, note TEXT);
		CREATE TABLE missing (id INTEGER NOT NULL) STRICT;
		CREATE TABLE other (id INT PRIMARY KEY) STRICT;
		CREATE TABLE descending (id INTEGER PRIMARY KEY DESC) STRICT;
		CREATE TABLE composite (id INTEGER, n INTEGER, PRIMARY KEY(id,n)) STRICT;
		CREATE TABLE no_rowid (id INTEGER PRIMARY KEY) WITHOUT ROWID, STRICT;
		CREATE TABLE collated (id INTEGER PRIMARY KEY, note TEXT COLLATE NOCASE) STRICT;
		CREATE TABLE indexed_table (id INTEGER PRIMARY KEY, note TEXT) STRICT;
		CREATE INDEX note_idx ON indexed_table(note);
		CREATE TABLE unsupported (id INTEGER PRIMARY KEY, val ANY) STRICT;
		CREATE TABLE generated (id INTEGER PRIMARY KEY, n INT AS (id+1)) STRICT;
		CREATE TABLE af_internal (id INTEGER PRIMARY KEY) STRICT;
		CREATE VIEW report AS SELECT * FROM missing;`)
	for _, name := range []string{"loose", "missing", "other", "descending", "composite", "no_rowid",
		"collated", "indexed_table", "unsupported", "generated", "af_internal", "report", "unknown"} {
		t.Run(name, func(t *testing.T) {
			out, err := sqliteMappingTable(t.Context(), db, c.DataSource{Driver: "sqlite"}, name)
			var public *apiError
			if !errors.As(err, &public) || (public.status != 404 && public.status != 422) || out.Signature != "" || len(out.Columns) != 0 {
				t.Fatalf("returned partial or unsafe catalog: %+v %v", out, err)
			}
		})
	}
}

func TestSQLiteLookupIndex(t *testing.T) {
	const ddl = `CREATE TABLE children(id INTEGER PRIMARY KEY, parent_id INTEGER, other INT) STRICT;`
	for _, index := range []string{
		"CREATE UNIQUE INDEX idx ON children(parent_id)",
		"CREATE INDEX idx ON children(parent_id) WHERE parent_id>0",
		"CREATE INDEX idx ON children(parent_id,other)",
		"CREATE INDEX idx ON children(parent_id DESC)",
		"CREATE INDEX idx ON children(parent_id COLLATE NOCASE)",
		"CREATE INDEX idx ON children(parent_id+1)",
	} {
		db := sqliteReadFixture(t, ddl+index)
		if _, err := sqliteMappingTable(t.Context(), db, c.DataSource{Driver: "sqlite"}, "children"); err == nil {
			t.Fatal("accepted", index)
		}
	}
	db := sqliteReadFixture(t, ddl+`
 CREATE TABLE parents(id INTEGER PRIMARY KEY,title TEXT) STRICT;
 INSERT INTO parents VALUES(77,'test');
 WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<100000)
 INSERT INTO children SELECT i,i%1000,NULL FROM n;
 CREATE INDEX child_parent_idx ON children(parent_id)`)
	src := c.DataSource{Driver: "sqlite"}
	catalog, err := sqliteMappingTable(t.Context(), db, src, "children")
	if err != nil || len(catalog.Indexes) != 2 || catalog.Indexes[1].Columns[0] != "parent_id" {
		t.Fatal("invalid lookup index", err)
	}
	if _, err := sqliteMappingTable(t.Context(), db, c.DataSource{Driver: "sqlite", SQLiteWritable: true}, "children"); err == nil {
		t.Fatal("writable indexed table accepted")
	}
	parent, err := sqliteMappingTable(t.Context(), db, src, "parents")
	if err != nil {
		t.Fatal(err)
	}
	table := func(catalog c.SourceTable) *mappedTable {
		return &mappedTable{db: db, source: src, namespace: "main", name: catalog.Name, keyColumn: "id", catalog: catalog, primary: true}
	}
	plan := &linkPlan{definition: c.Definition{Link: &c.Link{StorageBinding: &c.LinkStorageBinding{Mode: "foreign_key", ForeignKeySide: "target", ForeignKeyColumn: "parent_id"}}},
		sourceTables: []*mappedTable{table(parent)}, targetTables: []*mappedTable{table(catalog)}}
	predicate, err := externalLinkPredicate(plan, "in", "", c.Decision{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	query := "SELECT id FROM main.parents WHERE " + predicate.SQL
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, predicate.Args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	used := false
	for rows.Next() {
		var id, parent, aux int
		var detail string
		if err := rows.Scan(&id, &parent, &aux, &detail); err != nil {
			t.Fatal(err)
		}
		t.Log(detail)
		if strings.Contains(detail, "SEARCH") && strings.Contains(detail, "child_parent_idx") {
			used = true
		}
	}
	if rows.Err() != nil || !used {
		t.Fatal("foreign-key search missing", rows.Err())
	}
	var id int
	if err := db.QueryRow(query, predicate.Args...).Scan(&id); err != nil || id != 77 {
		t.Fatal(id, err)
	}
}
