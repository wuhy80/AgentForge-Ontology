package data

import (
	"context"
	"reflect"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLStorageMappingCatalog(t *testing.T) {
	f := newPlatformMutationFixture(t, "postgresql", func(d *c.Definition) {
		quantity := c.NewID()
		d.Schema.Properties = append(d.Schema.Properties,
			c.Property{ID: quantity, Name: "数量", DataType: "int64", Nullable: true},
			c.Property{ID: c.NewID(), Name: "启用", DataType: "boolean", Nullable: true},
			c.Property{ID: c.NewID(), Name: "时间", DataType: "timestamp", Nullable: true},
			c.Property{ID: c.NewID(), Name: "引用", DataType: "uuid", Nullable: true},
			c.Property{ID: c.NewID(), Name: "备注", DataType: "text", Nullable: true},
			c.Property{ID: c.NewID(), Name: "详情", DataType: "longtext", Nullable: true},
			c.Property{ID: c.NewID(), Name: "双倍", DataType: "decimal", Precision: 20, ReadOnly: true, Nullable: true,
				Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "add",
					Args: []c.CalculationField{{FieldID: quantity}, {FieldID: quantity}}}}},
		)
	})
	d := f.current.Definition
	primary := c.StorageMappingTable{
		DataSourceName: "平台默认存储", Driver: "postgresql", Namespace: "public",
		Table: tableName(d.ID), KeyColumn: "id", TenantColumn: "tenant_id",
	}
	// The virtual formula, system columns and any undeclared columns stay out.
	types := []string{"character varying(255)", "numeric(18,3)", "character varying(255)",
		"bigint", "boolean", "timestamp(6) with time zone", "character varying(36)", "text", "text"}
	check := func() {
		t.Helper()
		w := f.call("GET", "/storage-mapping", nil, "", 200)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("storage mapping must not be cached")
		}
		for _, key := range []string{`"host":`, `"username":`, `"password":`, `"passwordSet":`, `"values":`} {
			if strings.Contains(w.Body.String(), key) {
				t.Fatalf("storage mapping exposed %s", key)
			}
		}
		got := mutationDecode[c.SchemaStorageMapping](t, w)
		if !got.Managed || got.Mode != "schema_2_db" || got.SchemaID != d.ID || got.DefinitionETag != f.current.ETag ||
			!reflect.DeepEqual(got.Primary, primary) || len(got.Properties) != len(types) {
			t.Fatalf("unexpected managed table or definition: %+v, %d properties", got.Primary, len(got.Properties))
		}
		for i, typ := range types {
			p := d.Schema.Properties[i]
			want := c.StoragePropertyMapping{
				StorageMappingTable: primary, PropertyID: p.ID, PropertyName: p.Name,
				Column: columnName(p.ID), DatabaseType: typ, Exists: typ != "",
			}
			if !reflect.DeepEqual(got.Properties[i], want) {
				t.Fatalf("mapping for %s: got %+v, want %+v", p.Name, got.Properties[i], want)
			}
		}
	}
	check()

	// Keep the definition and gate unchanged. The next GET must reflect the
	// actual type modifier and dropped column, even with an extra live column.
	alter := "ALTER TABLE public." + pgManagedIdent(primary.Table) +
		" ALTER COLUMN " + pgManagedIdent(columnName(testFieldPrice)) + " TYPE numeric(22,5)," +
		" DROP COLUMN " + pgManagedIdent(columnName(testFieldDept)) + ", ADD COLUMN extra text"
	if _, err := f.engine.DB().ExecContext(t.Context(), alter); err != nil {
		t.Fatalf("alter mapping fixture: %T, state %s", err, postgresErrorCode(err))
	}
	types[1], types[2] = "numeric(22,5)", ""
	check()
}

func TestPostgreSQLStorageMappingTableIdentity(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	ctx := t.Context()
	tx, err := engine.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin mapping fixture: %T", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			t.Errorf("rollback mapping fixture: %T", err)
		}
	}()
	exec := func(stmt string) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("prepare mapping fixture: %T, state %s", err, postgresErrorCode(err))
		}
	}
	d := testDefinition()
	d.ID = c.NewID()
	d.Schema.Properties = d.Schema.Properties[:1]
	table, column := pgManagedIdent(tableName(d.ID)), pgManagedIdent(columnName(testFieldCode))
	shadow := pgManagedIdent(physical("mapping_", c.NewID()))
	check := func(want string) {
		t.Helper()
		var got c.SchemaStorageMapping
		if err := defaultStorageMapping(ctx, tx, engine.Capabilities().Driver, d, &got); err != nil {
			t.Fatalf("read mapping catalog: %T, state %s", err, postgresErrorCode(err))
		}
		if got.Primary.Namespace != "public" || got.Primary.Table != tableName(d.ID) || len(got.Properties) != 1 ||
			got.Properties[0].DatabaseType != want || got.Properties[0].Exists != (want != "") {
			t.Fatalf("unexpected mapping for public table, want type %q: %+v", want, got)
		}
	}

	// Keep all test DDL and the altered search path local to this transaction.
	exec("CREATE SCHEMA " + shadow)
	exec("CREATE TABLE " + shadow + "." + table + " (" + column + " boolean)")
	exec("SET LOCAL search_path TO " + shadow + ", public")
	check("")
	exec("CREATE TABLE public." + table + " (" + column + " varchar(91))")
	check("character varying(91)")
	exec("ALTER TABLE public." + table + " SET UNLOGGED")
	check("")
	exec("DROP TABLE public." + table)
	exec("CREATE VIEW public." + table + " AS SELECT 1 AS " + column)
	check("")
	exec("DROP VIEW public." + table)
	parent := pgManagedIdent(physical("parent_", c.NewID()))
	exec("CREATE TABLE public." + parent + " (" + column + " integer) PARTITION BY LIST (" + column + ")")
	exec("CREATE TABLE public." + table + " PARTITION OF public." + parent + " DEFAULT")
	check("")
}

func TestPostgreSQLStorageMappingAuthorization(t *testing.T) {
	f := newPlatformMutationFixture(t, "postgresql")
	d := f.current.Definition
	cfg := f.core.cfg
	var decisions []c.Decision
	cfg.Authorizer = authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != f.p.TenantID || p.Subject != f.p.Subject || req.Kind != c.KindSchema ||
			req.Operation != "definition.edit" || req.ResourceID != d.ID || len(decisions) == 0 {
			t.Fatal("unexpected mapping authorization request")
		}
		dec := decisions[0]
		decisions = decisions[1:]
		return dec, nil
	})
	f.handler = NewHandler(cfg)
	reject := func(status int, code string, checks ...c.Decision) {
		t.Helper()
		decisions = checks
		w := f.call("GET", "/storage-mapping", nil, "", status)
		if len(decisions) != 0 || mutationDecode[c.Error](t, w).Code != code || w.Header().Get("Cache-Control") != "no-store" ||
			strings.Contains(w.Body.String(), tableName(d.ID)) || strings.Contains(w.Body.String(), `"properties":`) {
			t.Fatalf("expected %s without mapping data after %d permission checks", code, len(checks))
		}
	}
	allow := c.Decision{Allow: true, State: "current", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
	denied := c.Decision{State: "denied"}
	changed := allow
	changed.State = "changed"
	reject(403, "forbidden", denied)
	projected := allow
	projected.ReadFields = []string{testFieldCode}
	reject(422, "unsupported_authorization", projected)
	conditional := allow
	conditional.RowFilter = &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("A")}
	reject(422, "unsupported_authorization", conditional)
	reject(403, "forbidden", allow, denied)
	reject(409, "authorization_changed", allow, changed)

	f.p.TenantID = c.NewID()
	reject(404, "not_found", allow)
	f.p.TenantID = d.TenantID
	for _, gate := range []struct{ status, sum string }{{"paused", f.current.ETag}, {"ready", digest(c.NewID())}} {
		if _, err := f.engine.DB().ExecContext(t.Context(), `UPDATE public.af_data_gates SET status=$1,digest=$2
			WHERE tenant_id=$3 AND definition_id=$4`, gate.status, gate.sum, d.TenantID, d.ID); err != nil {
			t.Fatalf("change mapping gate: %T", err)
		}
		reject(409, "mapping_unavailable", allow)
	}
}
