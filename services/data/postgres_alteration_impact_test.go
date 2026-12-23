package data

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// References may appear after preview, including private templates and later
// chunks of an import whose first target is an unrelated model.
func TestPostgreSQLManagedAlterationImpact(t *testing.T) {
	for _, name := range []string{"SavedAfterPreview", "CSVRemainingChunks", "UnreadableCSVPlan", "CSVScanBudget"} {
		t.Run(name, func(t *testing.T) { runPGAlterationImpact(t, name) })
	}
}

func runPGAlterationImpact(t *testing.T, name string) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	db, ctx := engine.DB(), t.Context()
	d := testDefinition()
	d.ID, d.TenantID, d.CategoryID, d.GroupID = c.NewID(), c.NewID(), c.NewID(), c.NewID()
	f := newPGAdditionClient(t, engine, d)
	original := c.PrepareRequest{OperationID: c.NewID(), Definition: d, Digest: digest(d)}
	f.publish("prepare", original, 200, "prepared")
	other := c.NewID()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS public."+pgManagedIdent(tableName(d.ID))); err != nil {
			t.Error(err)
		}
		for _, name := range []string{"af_data_csv_imports", "af_data_saved_queries", "af_data_gates"} {
			if _, err := db.ExecContext(ctx, "DELETE FROM public."+name+" WHERE tenant_id IN ($1,$2)", d.TenantID, other); err != nil {
				t.Error(err)
			}
		}
	})
	f.activate(original)
	next := cloneMigrationDefinition(d)
	next.Schema.Properties[1].Precision = 22
	req := c.PrepareRequest{OperationID: c.NewID(), Definition: next, Digest: digest(next), PreviousDigest: original.Digest}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	preview := func(want c.FieldRetirementImpact) {
		t.Helper()
		want.FieldID = testFieldPrice
		w := f.call("POST", "/internal/publications/preview", req, "", 200)
		res := mutationDecode[c.PrepareResult](t, w)
		if !slices.Equal(res.FieldRetirement, []c.FieldRetirementImpact{want}) || len(res.Statements) == 0 {
			t.Fatalf("preview impact %+v, want %+v and a migration plan", res.FieldRetirement, want)
		}
	}
	blocked := func() {
		t.Helper()
		f.publish("prepare", req, 422, "field_retirement_blocked")
		var ready bool
		if err := db.QueryRowContext(ctx, "SELECT status='ready' AND digest=$3 FROM af_data_gates WHERE tenant_id=$1 AND definition_id=$2", d.TenantID, d.ID, original.Digest).Scan(&ready); err != nil || !ready {
			t.Fatal("blocked migration changed the gate")
		}
	}
	clear := c.FieldRetirementImpact{}
	preview(clear)
	alt := c.NewID()
	insertJob := func(first string, plan any, chunks [][]c.TransactionOperation) {
		exec(`INSERT INTO af_data_csv_imports
  (tenant_id,subject_id,id,schema_id,schema_etag,request_hash,fingerprint,status,chunk_data,total_chunks,expires_at,mapped_target)
  VALUES ($1,$2,$3,$4,$5,'','','paused',$6,$7,NOW()+interval '1 hour',$8)`, d.TenantID, c.NewID(), c.NewID(), first, original.Digest, []byte(raw(chunks)), len(chunks), plan)
	}
	chunk := func(schema, key string) []c.TransactionOperation {
		return []c.TransactionOperation{{Operation: "create", SchemaID: schema, SchemaETag: original.Digest, Values: map[string]json.RawMessage{key: raw("1.000")}}}
	}
	purge := func() { exec("DELETE FROM af_data_csv_imports WHERE tenant_id=$1", d.TenantID) }
	switch name {
	case "SavedAfterPreview":
		// Use a different owner in the same tenant and the same stable IDs in
		// another tenant. Only the former is a dependency.
		input := c.SavedQueryInput{Name: "价格查询", Query: c.QuerySpec{From: c.Source{SchemaID: d.ID}, Select: []string{testFieldPrice}}}
		input.Source.Kind = "visual"
		insert := func(tenant string) {
			exec(`INSERT INTO af_data_saved_queries (tenant_id,user_id,id,name,name_key,template_json,etag,created_at,updated_at)
    VALUES ($1,$2,$3,$4,$5,$6,$7,NOW(),NOW())`, tenant, c.NewID(), c.NewID(), input.Name, nameKey(input.Name), string(raw(input)), digest(input))
		}
		insert(other)
		preview(clear)
		insert(d.TenantID)
		blocked()
		preview(c.FieldRetirementImpact{SavedQuery: true})
		exec("DELETE FROM af_data_saved_queries WHERE tenant_id=$1", d.TenantID)
		preview(clear)

	case "CSVRemainingChunks":
		insertJob(d.ID, nil, [][]c.TransactionOperation{chunk(d.ID, testFieldPrice), chunk(d.ID, testFieldCode)})
		preview(c.FieldRetirementImpact{CSVImport: true})
		blocked()
		exec("UPDATE af_data_csv_imports SET next_chunk=1 WHERE tenant_id=$1", d.TenantID)
		preview(clear)
		plan := csvTargetPlan{Chunks: []csvChunkTarget{{SchemaID: alt, ETag: original.Digest}, {SchemaID: d.ID, ETag: original.Digest}}}
		insertJob(alt, string(raw(plan)), [][]c.TransactionOperation{chunk(alt, testFieldCode), chunk(d.ID, d.Schema.Properties[1].Name)})
		blocked()
		preview(c.FieldRetirementImpact{CSVImport: true})
		exec("UPDATE af_data_csv_imports SET expires_at=NOW()-interval '1 hour' WHERE tenant_id=$1", d.TenantID)
		preview(clear)
		purge()

	case "UnreadableCSVPlan":
		insertJob(alt, `{"chunks":[{"schemaId":"\u0000"}]}`, [][]c.TransactionOperation{chunk(alt, testFieldCode)})
		preview(c.FieldRetirementImpact{ScanIncomplete: true})
		blocked()
		purge()

	case "CSVScanBudget":
		for i := 0; i < 33; i++ {
			insertJob(d.ID, nil, [][]c.TransactionOperation{chunk(d.ID, testFieldCode)})
		}
		preview(c.FieldRetirementImpact{ScanIncomplete: true})
		blocked()
		purge()
	}
	preview(clear)
	f.publish("prepare", req, 200, "prepared")
	f.activate(req)
}
