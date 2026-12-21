package data

import (
	"errors"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedCatalog(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	ctx := t.Context()
	tx, err := engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin catalog fixture: %T", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			t.Errorf("roll back catalog fixture: %T", err)
		}
	}()
	exec := func(t *testing.T, statement string) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			t.Fatalf("catalog fixture DDL failed: %T", err)
		}
	}
	changed := func(t *testing.T, spec pgManagedTable) {
		t.Helper()
		err := verifyPostgresManagedTable(t.Context(), tx, spec)
		var failure *apiError
		if !errors.As(err, &failure) || failure.status != 422 || failure.code != "physical_schema_changed" {
			t.Fatalf("expected physical_schema_changed, got %T", err)
		}
	}
	valid := func(spec pgManagedTable) {
		t.Helper()
		if err := verifyPostgresManagedTable(ctx, tx, spec); err != nil {
			t.Fatalf("valid catalog rejected: %T", err)
		}
	}

	prefix := "catalog_" + strings.ReplaceAll(c.NewID(), "-", "")
	parent, edge := prefix+"_parent", prefix+"_edge"
	tenant := pgManagedColumn{name: "tenant_id", dataType: "character varying(128)", binaryCollation: true}
	id := pgManagedColumn{name: "id", dataType: "character varying(36)", binaryCollation: true}
	etag := pgManagedColumn{name: "etag", dataType: id.dataType, binaryCollation: true}
	schema := pgManagedTable{
		name: parent,
		columns: []pgManagedColumn{
			tenant, id, etag,
			{name: "label", dataType: "character varying(255)", binaryCollation: true},
			{name: "description", dataType: "text", nullable: true, binaryCollation: true},
			{name: "amount", dataType: "numeric(18,2)", nullable: true},
			{name: "enabled", dataType: "boolean"},
		},
		indexes: []pgManagedIndex{
			{name: parent + "_pk", columns: []string{"tenant_id", "id"}, primary: true, unique: true},
			{name: parent + "_label", columns: []string{"tenant_id", "label"}, unique: true},
		},
	}
	link := pgManagedTable{
		name: edge,
		columns: []pgManagedColumn{
			tenant, id,
			{name: "source_id", dataType: id.dataType, binaryCollation: true},
			{name: "target_id", dataType: id.dataType, binaryCollation: true},
			etag,
			{name: "valid_from", dataType: "timestamp(6) with time zone"},
			{name: "order_key", dataType: "bigint"},
			{name: "edge_values", dataType: "jsonb", nullable: true},
		},
		indexes: []pgManagedIndex{
			{name: edge + "_pk", columns: []string{"tenant_id", "id"}, primary: true, unique: true},
			{name: edge + "_source", columns: []string{"tenant_id", "source_id"}},
		},
		foreignKeys: []pgManagedForeignKey{
			{name: edge + "_src_fk", column: "source_id", target: parent},
			{name: edge + "_dst_fk", column: "target_id", target: parent},
		},
	}
	changed(t, schema)
	for _, spec := range []pgManagedTable{schema, link} {
		for _, statement := range spec.statements() {
			exec(t, statement)
		}
		valid(spec)
	}
	// A referenced Schema acquires internal FK triggers but remains valid.
	valid(schema)
	var locked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT FROM pg_catalog.pg_locks WHERE pid=pg_catalog.pg_backend_pid()
		AND relation=$1::text::regclass AND granted AND mode='ShareUpdateExclusiveLock')`,
		"public."+pgManagedIdent(edge)).Scan(&locked); err != nil || !locked {
		t.Fatalf("catalog verification did not retain its relation lock: %T", err)
	}

	// Every drift starts from the same two valid tables. All DDL, including the
	// setup above, is rolled back even if an assertion fails.
	drift := func(name string, spec pgManagedTable, statements ...string) {
		t.Run(name, func(t *testing.T) {
			exec(t, "SAVEPOINT catalog_drift")
			defer func() {
				exec(t, "ROLLBACK TO SAVEPOINT catalog_drift")
				exec(t, "RELEASE SAVEPOINT catalog_drift")
			}()
			for _, statement := range statements {
				exec(t, statement)
			}
			changed(t, spec)
		})
	}
	p := "public." + pgManagedIdent(parent)
	e := "public." + pgManagedIdent(edge)
	alter := "ALTER TABLE " + p + " "
	alterEdge := "ALTER TABLE " + e + " "
	drift("view", link, "DROP TABLE "+e, "CREATE VIEW "+e+" AS SELECT 1 AS id")
	drift("unlogged", link, alterEdge+"SET UNLOGGED")
	drift("extra column", schema, alter+"ADD COLUMN extra bigint")
	drift("missing column", schema, alter+"DROP COLUMN enabled")
	drift("column order", schema, alter+"DROP COLUMN amount", alter+"ADD COLUMN amount numeric(18,2)")
	drift("numeric scale", schema, alter+"ALTER COLUMN amount TYPE numeric(18,3)")
	drift("timestamp precision", link, alterEdge+"ALTER COLUMN valid_from TYPE timestamp(3) with time zone")
	drift("collation", schema, alter+`ALTER COLUMN description TYPE text COLLATE "default"`)
	drift("nullable", schema, alter+"ALTER COLUMN enabled DROP NOT NULL")
	drift("default", schema, alter+"ALTER COLUMN enabled SET DEFAULT false")
	drift("identity", link, alterEdge+"ALTER COLUMN order_key ADD GENERATED ALWAYS AS IDENTITY")
	drift("generated", schema, alter+"DROP COLUMN enabled",
		alter+"ADD COLUMN enabled boolean GENERATED ALWAYS AS (amount IS NOT NULL) STORED NOT NULL")
	drift("check", schema, alter+"ADD CHECK (amount >= 0)")
	drift("trigger", schema, "CREATE TRIGGER catalog_trigger BEFORE UPDATE ON "+p+
		" FOR EACH ROW EXECUTE FUNCTION pg_catalog.suppress_redundant_updates_trigger()")
	drift("policy without RLS", schema, "CREATE POLICY catalog_policy ON "+p+" USING (true)")
	drift("RLS", schema, alter+"ENABLE ROW LEVEL SECURITY")
	drift("rule", schema, "CREATE RULE catalog_rule AS ON DELETE TO "+p+" DO INSTEAD NOTHING")
	drift("primary name", link, alterEdge+"RENAME CONSTRAINT "+pgManagedIdent(edge+"_pk")+" TO "+pgManagedIdent(edge+"_other"))
	drift("primary replaced by unique index", link, alterEdge+"DROP CONSTRAINT "+pgManagedIdent(edge+"_pk"),
		"CREATE UNIQUE INDEX "+pgManagedIdent(edge+"_pk")+" ON "+e+" (tenant_id,id)")
	drift("extra index", link, "CREATE INDEX "+pgManagedIdent(edge+"_extra")+" ON "+e+" (order_key)")
	unique := pgManagedIdent(parent + "_label")
	dropIndex := "DROP INDEX public." + unique
	drift("missing index", schema, dropIndex)
	drift("uniqueness", schema, dropIndex, "CREATE INDEX "+unique+" ON "+p+" (tenant_id,label)")
	for _, tc := range []struct{ name, keys string }{
		{"key order", "(label,tenant_id)"},
		{"direction", "(tenant_id,label DESC)"},
		{"null order", "(tenant_id,label NULLS FIRST)"},
		{"partial", "(tenant_id,label) WHERE enabled"},
		{"expression", "(tenant_id,lower(label))"},
		{"include", "(tenant_id,label) INCLUDE (amount)"},
		{"index collation", `(tenant_id,label COLLATE "default")`},
		{"operator class", "(tenant_id,label varchar_pattern_ops)"},
		{"nulls not distinct", "(tenant_id,label) NULLS NOT DISTINCT"},
	} {
		drift(tc.name, schema, dropIndex, "CREATE UNIQUE INDEX "+unique+" ON "+p+" "+tc.keys)
	}
	fk := pgManagedIdent(edge + "_src_fk")
	dropFK := alterEdge + "DROP CONSTRAINT " + fk
	addFK := alterEdge + "ADD CONSTRAINT " + fk + " FOREIGN KEY (tenant_id,source_id) REFERENCES "
	ref := addFK + p + " (tenant_id,id)"
	restrict := " ON DELETE RESTRICT ON UPDATE RESTRICT"
	drift("missing FK", link, dropFK)
	drift("extra FK", link, alterEdge+"ADD FOREIGN KEY (tenant_id,etag) REFERENCES "+p+" (tenant_id,id)"+restrict)
	drift("FK column", link, dropFK, alterEdge+"ADD CONSTRAINT "+fk+" FOREIGN KEY (tenant_id,etag) REFERENCES "+p+" (tenant_id,id)"+restrict)
	drift("FK order", link, dropFK, alterEdge+"ADD CONSTRAINT "+fk+" FOREIGN KEY (source_id,tenant_id) REFERENCES "+p+" (id,tenant_id)"+restrict)
	drift("FK target", link, dropFK, addFK+e+" (tenant_id,id)"+restrict)
	drift("FK target column", link, dropFK, addFK+p+" (tenant_id,label)"+restrict)
	drift("FK delete rule", link, dropFK, ref+" ON DELETE CASCADE ON UPDATE RESTRICT")
	drift("FK update rule", link, dropFK, ref+" ON DELETE RESTRICT ON UPDATE NO ACTION")
	drift("unvalidated FK", link, dropFK, ref+restrict+" NOT VALID")
	drift("deferrable FK", link, dropFK, ref+restrict+" DEFERRABLE")
	valid(schema)
	valid(link)
}
