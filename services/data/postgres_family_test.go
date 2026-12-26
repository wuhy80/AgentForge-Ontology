package data

import (
	"context"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func newPGFamilyFixture(t *testing.T, mutations ...func(*c.Definition)) *subtypeFixture {
	t.Helper()
	f := newPlatformSubtypeFixture(t, "postgresql", mutations...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_schema_family_members", "af_data_schema_families", "af_data_schema_migrations", "af_data_saved_queries", "af_data_csv_imports"} {
			if _, err := f.engine.DB().ExecContext(ctx, "DELETE FROM "+table+" WHERE tenant_id=$1", f.p.TenantID); err != nil {
				t.Errorf("cleanup %s: %T", table, err)
			}
		}
	})
	return f
}

func TestPostgreSQLSchemaFamilyAdditionAndRecovery(t *testing.T) {
	f := newPGFamilyFixture(t)
	// The ancestor addition precedes this existing local field logically, but
	// PostgreSQL appends the new column physically.
	child := cloneMigrationDefinition(f.children[1].Definition)
	child.ID, child.Name = c.NewID(), "本地声明子类"
	local := c.Property{ID: c.NewID(), Name: "本地备注", DataType: "string", Default: raw("原值")}
	child.Schema.Properties = append(child.Schema.Properties, local)
	f.children = append(f.children, f.publishSubtype(t, child))
	var ops []c.TransactionOperation
	for i, cur := range f.children {
		ops = append(ops, transactionCreate(cur.Definition.ID, string(rune('a'+i)), string(rune('A'+i))))
	}
	f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: ops}, false, 200)
	q := c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Select: []string{testFieldCode}, Page: c.Page{Limit: 1}}
	before := f.query(t, q, 200)
	if !before.HasMore || before.NextCursor == "" {
		t.Fatal("missing continuation")
	}
	m, field := familyTestManifest(t, f, c.Index{ID: c.NewID(), Name: "族编码唯一", Unique: true, FieldIDs: []string{testFieldCode}})
	call := func(phase string, want int) c.SchemaFamilyMigrationResult {
		t.Helper()
		w := familyTestCall(t, f, "/internal/schema-families/"+phase, m)
		familyTestExpect(t, w, want)
		if want != 200 {
			return c.SchemaFamilyMigrationResult{}
		}
		return mutationDecode[c.SchemaFamilyMigrationResult](t, w)
	}
	preview := call("preview", 200)
	familyTestStatus(t, f, m, "ready")
	if len(preview.Members) != len(m.Members) {
		t.Fatal("preview omitted members")
	}
	call("activate", 409)
	// Reject the last receipt after all member statements. DDL, backfills,
	// reservations and gates must roll back together.
	db := f.engine.DB()
	constraint := pgManagedIdent(physical("fault_", c.NewID()))
	if _, err := db.ExecContext(t.Context(), "ALTER TABLE af_data_schema_families ADD CONSTRAINT "+constraint+" CHECK (operation_id <> '"+m.OperationID+"' OR status <> 'prepared') NOT VALID"); err != nil {
		t.Fatal(err)
	}
	remove := "ALTER TABLE af_data_schema_families DROP CONSTRAINT IF EXISTS " + constraint
	t.Cleanup(func() {
		if _, err := db.Exec(remove); err != nil {
			t.Error(err)
		}
	})
	w := familyTestCall(t, f, "/internal/schema-families/prepare", m)
	if w.Code < 500 {
		t.Fatalf("expected receipt failure, got %d", w.Code)
	}
	familyTestStatus(t, f, m, "ready")
	for _, table := range []string{"af_data_schema_family_members", "af_data_schema_families", "af_data_schema_migrations"} {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=$1", f.p.TenantID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("partial receipt in %s", table)
		}
	}
	if _, err := db.ExecContext(t.Context(), remove); err != nil {
		t.Fatal(err)
	}
	call("preview", 200)
	// Concurrent identical prepares must materialize exactly one plan.
	var replies [4]*httptest.ResponseRecorder
	var wg sync.WaitGroup
	for i := range replies {
		wg.Go(func() { replies[i] = familyTestCall(t, f, "/internal/schema-families/prepare", m) })
	}
	wg.Wait()
	applied := 0
	limited := 0
	for _, reply := range replies {
		// The normal handler limits concurrent publication requests. Once
		// all four have returned, replay only explicitly throttled attempts.
		if reply.Code == 429 && mutationDecode[c.Error](t, reply).Code == "data_busy" {
			limited++
			reply = familyTestCall(t, f, "/internal/schema-families/prepare", m)
		}
		familyTestExpect(t, reply, 200)
		out := mutationDecode[c.SchemaFamilyMigrationResult](t, reply)
		if out.Status != "prepared" || len(out.Members) != len(m.Members) {
			t.Fatal("incomplete preparation")
		}
		if len(out.Members[0].Statements) > 0 {
			applied++
			for i, member := range out.Members {
				if len(member.Statements) == 0 || !slices.Equal(member.Statements, preview.Members[i].Statements) {
					t.Fatal("preview mismatch")
				}
			}
		}
	}
	t.Logf("prepares=4 admitted=%d limited=%d applied=%d", 4-limited, limited, applied)
	if limited == len(replies) || applied != 1 {
		t.Fatalf("applied %d times", applied)
	}
	familyTestStatus(t, f, m, "prepared")
	f.query(t, q, 409)
	call("activate", 409)
	wrong := m
	wrong.Members = slices.Clone(m.Members)
	wrong.Members[0].OperationID = c.NewID()
	wrong.ManifestDigest = c.SchemaFamilyMigrationDigest(wrong)
	familyTestExpect(t, familyTestCall(t, f, "/internal/schema-families/prepare", wrong), 409)
	item := m.Members[0]
	familyTestExpect(t, familyTestCall(t, f, "/internal/publications/prepare", familyPrepareRequest(item)), 409)
	familyTestSetCurrent(f, m)
	call("activate", 200)
	familyTestStatus(t, f, m, "ready")
	for _, phase := range []string{"prepare", "activate"} {
		if out := call(phase, 200); out.Status != "ready" || len(out.Members[0].Statements) != 0 {
			t.Fatal("replay changed completed family")
		}
	}
	q.Page.Cursor = before.NextCursor
	f.query(t, q, 422)
	q.Page = c.Page{Limit: 10}
	q.Select = []string{field.ID}
	rows := f.query(t, q, 200).Data
	if len(rows) != len(ops) {
		t.Fatal("missing child records")
	}
	for _, row := range rows {
		if string(row.Values[field.ID]) != string(raw("统一默认")) {
			t.Fatal("missing inherited backfill")
		}
	}
	var note string
	if err := db.QueryRow("SELECT "+pgManagedIdent(columnName(local.ID))+" FROM "+pgManagedIdent(tableName(child.ID))+" WHERE tenant_id=$1", f.p.TenantID).Scan(&note); err != nil || note != "原值" {
		t.Fatal("local column changed")
	}
}

func TestPostgreSQLSubtypeEmptyAggregate(t *testing.T) {
	f := newPGFamilyFixture(t)
	for _, child := range f.children {
		f.decisions[child.Definition.ID+":instance.query"] = c.Decision{Allow: false, State: "subtype-policy"}
	}
	q := c.QuerySpec{From: c.Source{SchemaID: f.root.Definition.ID}, IncludeSubtypes: true, Page: c.Page{Limit: 10}, Aggregate: &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mCount", Op: "count"}, {ID: "mSum", Op: "sum", Field: testFieldPrice}}}}
	rows := f.query(t, q, 200).AggregateRows
	if len(rows) != 1 || string(rows[0].Values["mCount"]) != `"0"` || string(rows[0].Values["mSum"]) != "null" {
		t.Fatal("empty subtype aggregate must preserve count and NULL")
	}
}
