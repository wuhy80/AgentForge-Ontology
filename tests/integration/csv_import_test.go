package integration_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
)

func verifyModelEvolutionCSVImport(t *testing.T, ctx context.Context, cfg data.Config, admin, revoked *publicSecurityHTTP,
	metaURL, dataURL string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "CSV import fixture", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{Name: "Title", DataType: "string", Required: true}},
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
	revoked.request("POST", metaURL+"/metadata/auth/logout", nil, nil, 204, nil)
	workerCtx, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		data.RunCSVImportWorker(workerCtx, cfg)
	}()
	defer func() { stop(); <-stopped }()
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		var success, denied c.CSVImportStatus
		admin.request("GET", path+"/"+good, nil, nil, 200, &success)
		admin.request("GET", path+"/"+blocked, nil, nil, 200, &denied)
		if success.Status == "failed" {
			t.Fatalf("authorized job failed: %+v", success.Error)
		}
		if success.Status == "succeeded" && denied.Status == "failed" {
			if success.Completed != 2 || denied.Completed != 0 || denied.Error == nil || denied.Error.Code != "import_session_changed" {
				t.Fatalf("unexpected progress: %+v / %+v", success, denied)
			}
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("timed out waiting for CSV imports")
}
