package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
)

func verifyModelEvolutionCSVImport(t *testing.T, ctx context.Context, cfg data.Config, admin, revoked *publicSecurityHTTP,
	metaURL, dataURL string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	title := c.NewID()
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "CSV import fixture", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: title, Name: "Title", DataType: "string", Required: true}},
		Indexes: []c.Index{{ID: c.NewID(), Name: "标题唯一", Unique: true, FieldIDs: []string{title}}},
	}})
	t.Cleanup(func() {
		for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			if _, err := cfg.Engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", schema.Definition.TenantID); err != nil {
				t.Error(err)
			}
		}
	})
	path := dataURL + "/data/csv-imports"
	post := func(session *publicSecurityHTTP, chunks [][]c.TransactionOperation) string {
		id := c.NewID()
		session.request("POST", path, c.CSVImportRequest{SchemaID: schema.Definition.ID, ETag: schema.ETag, Chunks: chunks},
			map[string]string{"Idempotency-Key": id}, 202, nil)
		return id
	}
	row := func(key, value string) c.TransactionOperation {
		raw, _ := json.Marshal(value)
		return c.TransactionOperation{SchemaID: schema.Definition.ID, SchemaETag: schema.ETag, Operation: "create",
			ClientKey: key, Values: map[string]json.RawMessage{schema.Definition.Schema.Properties[0].ID: raw}}
	}
	good := post(admin, [][]c.TransactionOperation{{row("1", "first")}, {row("2", "second")}})
	blocked := post(revoked, [][]c.TransactionOperation{{row("1", "revoked")}})
	repaired := post(admin, [][]c.TransactionOperation{{row("keep", "third"), row("skip", "third")}})
	revoked.request("POST", metaURL+"/metadata/auth/logout", nil, nil, 204, nil)
	workerCtx, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		data.RunCSVImportWorker(workerCtx, cfg)
	}()
	defer func() { stop(); <-stopped }()
	wait := func(id, status string) c.CSVImportStatus {
		t.Helper()
		var job c.CSVImportStatus
		for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); {
			admin.request("GET", path+"/"+id, nil, nil, 200, &job)
			if job.Status != "queued" {
				if job.Status != status {
					t.Fatalf("expected %s, got %+v", status, job)
				}
				return job
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for CSV job %s", id)
		return job
	}
	success, denied := wait(good, "succeeded"), wait(blocked, "failed")
	if success.Completed != 2 || denied.Completed != 0 || denied.Error == nil || denied.Error.Code != "import_session_changed" {
		t.Fatalf("unexpected progress: %+v / %+v", success, denied)
	}
	failed := wait(repaired, "failed")
	if failed.Error == nil || failed.Error.Code != "constraint_conflict" || failed.Error.ClientKey != "" {
		t.Fatalf("unexpected constraint failure: %+v", failed.Error)
	}
	repairPath := path + "/" + repaired + "/failed-chunk"
	var repair c.CSVImportRepair
	admin.request("GET", repairPath, nil, nil, 200, &repair)
	if !repair.CanSkipRows || !slices.Equal(repair.ClientKeys, []string{"keep", "skip"}) {
		t.Fatalf("unexpected repair options: %+v", repair)
	}
	admin.request("PUT", repairPath, c.CSVImportCorrection{Revision: repair.Revision, SkipClientKeys: []string{"skip"}}, nil, 200, nil)
	done := wait(repaired, "succeeded")
	if done.Completed != 1 || done.SkippedRows != 1 || !slices.Equal(done.Skipped, []c.CSVImportSkippedRow{{Chunk: 1, ClientKey: "skip"}}) {
		t.Fatalf("unexpected repaired job: %+v", done)
	}
	var result c.QueryResult
	admin.request("POST", dataURL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema.Definition.ID}, Select: []string{title}, Page: c.Page{Limit: 10}}, nil, 200, &result)
	var values []string
	for _, record := range result.Data {
		values = append(values, string(record.Values[title]))
	}
	slices.Sort(values)
	if !slices.Equal(values, []string{`"first"`, `"second"`, `"third"`}) {
		t.Fatal("business records do not match the retained import rows")
	}
}
