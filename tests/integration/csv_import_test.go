package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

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
	verifyCSVImportSession(t, ctx, cfg, admin, revoked, metaURL, dataURL, schema)
}

func csvImportSource(t *testing.T, dsn string) *c.DataSourceInput {
	t.Helper()
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		input := crossLinkPostgresSource(t, dsn)
		if !strings.HasPrefix(input.Database, "security_csv_") {
			t.Fatal("CSV fixture requires an isolated security_csv_ database")
		}
		input.Name, input.TenantIsolation = "CSV 导入隔离来源", "dedicated"
		return input
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.Net != "tcp" || !strings.HasPrefix(cfg.DBName, "security_csv_") {
		t.Fatal("CSV fixture requires an isolated security_csv_ MySQL database")
	}
	host, portText, err := net.SplitHostPort(cfg.Addr)
	port, portErr := strconv.Atoi(portText)
	if err != nil || portErr != nil || host != "127.0.0.1" {
		t.Fatal("CSV fixture requires a loopback MySQL endpoint")
	}
	return &c.DataSourceInput{Name: "CSV 导入隔离来源", Driver: "mysql", Host: host, Port: port, Database: cfg.DBName,
		Username: cfg.User, Password: &cfg.Passwd, TLSMode: "disable", TenantIsolation: "dedicated", Enabled: true}
}

func verifyMappedCSVImportSession(t *testing.T, ctx context.Context, cfg data.Config, admin, revoked *publicSecurityHTTP,
	metaURL, dataURL string, publish func(c.Definition) c.CurrentDefinition, tenant string, input c.DataSourceInput, dsn string) {
	t.Helper()
	var source c.DataSource
	admin.request("POST", dataURL+"/data/sources", input, nil, 201, &source)
	db, err := sql.Open(map[string]string{"postgresql": "pgx", "mysql": "mysql"}[source.Driver], dsn)
	if err != nil {
		t.Fatal("open isolated CSV source")
	}
	table := "csv_" + strings.ReplaceAll(c.NewID(), "-", "")
	t.Cleanup(func() {
		defer db.Close()
		if _, err := db.Exec("DROP TABLE IF EXISTS " + table); err != nil {
			t.Error(err)
		}
		for _, name := range []string{"af_data_mapped_steps", "af_data_mapped_targets", "af_data_sources"} {
			if _, err := cfg.Engine.DB().Exec("DELETE FROM "+name+" WHERE tenant_id=?", tenant); err != nil {
				t.Error(err)
			}
		}
	})
	title := c.NewID()
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "CSV mapped import " + source.TenantIsolation, Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Table: table, IDColumn: "id"},
		Properties: []c.Property{{ID: title, Name: "Title", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "title"}}},
		Indexes:    []c.Index{{ID: c.NewID(), Name: "标题唯一", Unique: true, FieldIDs: []string{title}}},
	}})
	if err := data.InitializeMappedWrites(ctx, cfg, tenant, schema.Definition.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, name := range []string{"af_source_write_receipts", "af_source_write_outbox", "af_source_write_gates", "af_source_write_shared_owners", "af_source_write_identity"} {
			stmt := "DELETE FROM " + name + " WHERE tenant_id=?"
			if source.Driver == "postgresql" {
				stmt = "DELETE FROM public." + name + " WHERE tenant_id=$1"
			}
			if _, err := db.Exec(stmt, tenant); err != nil {
				t.Error(err)
			}
		}
	})
	verifyCSVImportSession(t, ctx, cfg, admin, revoked, metaURL, dataURL, schema)
}

func verifyCSVImportSession(t *testing.T, ctx context.Context, cfg data.Config, admin, revoked *publicSecurityHTTP, metaURL, dataURL string, schema c.CurrentDefinition) {
	t.Helper()
	title := schema.Definition.Schema.Properties[0].ID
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
	var paused c.CSVImportStatus
	admin.request("PUT", path+"/"+good+"/pause", c.CSVImportPause{Paused: true}, nil, 200, &paused)
	if paused.Status != "paused" || paused.ControlRevision != 1 {
		t.Fatalf("unexpected pause: %+v", paused)
	}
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
	denied := wait(blocked, "failed")
	if held := wait(good, "paused"); held.Completed != 0 {
		t.Fatalf("paused import advanced: %+v", held)
	}
	admin.request("PUT", path+"/"+good+"/pause", c.CSVImportPause{ControlRevision: paused.ControlRevision}, nil, 200, nil)
	success := wait(good, "succeeded")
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
