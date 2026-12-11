package integration_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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

func verifyCSVFieldReplacement(t *testing.T, ctx context.Context, cfg data.Config, admin, foreign *publicSecurityHTTP, metaURL, dataURL string, publish func(c.Definition) c.CurrentDefinition) {
	source, dest := c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "导入绑定迁移", Schema: &c.Schema{Mode: "schema_2_db", Properties: []c.Property{{ID: source, Name: "旧备注", DataType: "string", Nullable: true}}}})
	other := publish(c.Definition{Kind: c.KindSchema, Name: "导入绑定旁路", Schema: &c.Schema{Mode: "schema_2_db", Properties: []c.Property{{ID: source, Name: "原值", DataType: "string", Nullable: true}}}})
	row := func(m c.CurrentDefinition, v string) []c.TransactionOperation {
		val, _ := json.Marshal(v)
		return []c.TransactionOperation{{Operation: "create", ClientKey: "1", SchemaID: m.Definition.ID, SchemaETag: m.ETag, Values: map[string]json.RawMessage{source: val}}}
	}
	id := c.NewID()
	base := dataURL + "/data/csv-imports"
	path := base + "/" + id
	input := c.CSVImportRequest{SchemaID: model.Definition.ID, ETag: model.ETag, MultiSource: true, Chunks: [][]c.TransactionOperation{row(model, "已提交"), row(model, "待迁移"), row(other, "保留")}}
	admin.request("POST", base, input, map[string]string{"Idempotency-Key": id}, 202, nil)
	t.Cleanup(func() {
		for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			if _, err := cfg.Engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", model.Definition.TenantID); err != nil {
				t.Error(err)
			}
		}
	})
	workers, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); data.RunCSVImportWorker(workers, cfg) }()
	defer func() { stop(); <-done }()
	wait := func(count int) {
		t.Helper()
		for deadline := time.Now().Add(18 * time.Second); time.Now().Before(deadline); {
			var state c.CSVImportStatus
			admin.request("GET", path, nil, nil, 200, &state)
			if state.Completed == count {
				return
			}
			if state.Status != "queued" {
				t.Fatalf("unexpected checkpoint: %+v", state)
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("CSV worker did not reach the requested checkpoint")
	}
	wait(1)
	var paused c.CSVImportStatus
	admin.request("PUT", path+"/pause", c.CSVImportPause{Paused: true}, nil, 200, &paused)
	if paused.Completed != 1 {
		t.Fatal("missed target checkpoint")
	}
	def := metaURL + "/metadata/definitions/" + model.Definition.ID
	model.Definition.Schema.Properties = append(model.Definition.Schema.Properties, c.Property{ID: dest, Name: "新备注", DataType: "string", Nullable: true})
	draft := admin.request("PUT", def+"/draft", model.Definition, map[string]string{"If-Match": `"` + model.ETag + `"`}, 200, nil)
	admin.request("POST", def+"/publish", nil, map[string]string{"If-Match": draft.Get("ETag")}, 200, nil)
	admin.request("GET", def, nil, nil, 200, &model)
	change := c.CSVImportFieldReplacement{SchemaID: model.Definition.ID, SchemaETag: model.ETag, FromFieldID: source, ToFieldID: dest, Revision: &paused.Revision, ControlRevision: &paused.ControlRevision}
	foreign.request("PUT", path+"/field-binding", change, nil, 404, nil)
	var rebound c.CSVImportStatus
	admin.request("PUT", path+"/field-binding", change, nil, 200, &rebound)
	if rebound.Status != "paused" || rebound.Completed != 1 || rebound.Revision != 1 || rebound.ControlRevision != 2 {
		t.Fatal("unexpected state after changing pending bindings")
	}
	admin.request("PUT", path+"/field-binding", change, nil, 409, nil)
	admin.request("PUT", path+"/pause", c.CSVImportPause{ControlRevision: rebound.ControlRevision}, nil, 200, nil)
	wait(3)
	query := func(id string, fields []string) []c.Instance {
		var result c.QueryResult
		admin.request("POST", dataURL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: id}, Select: fields, Page: c.Page{Limit: 10}}, nil, 200, &result)
		return result.Data
	}
	dataRows := query(model.Definition.ID, []string{source, dest})
	if len(dataRows) != 2 || !slices.ContainsFunc(dataRows, func(r c.Instance) bool {
		return string(r.Values[source]) == `"已提交"` && string(r.Values[dest]) == "null"
	}) ||
		!slices.ContainsFunc(dataRows, func(r c.Instance) bool {
			return string(r.Values[source]) == "null" && string(r.Values[dest]) == `"待迁移"`
		}) {
		t.Fatal("field migration changed committed values or lost a pending row")
	}
	otherRows := query(other.Definition.ID, []string{source})
	if len(otherRows) != 1 || string(otherRows[0].Values[source]) != `"保留"` {
		t.Fatal("changed unrelated target")
	}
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
	schema := publishCSVImportSource(t, ctx, cfg, admin, dataURL, publish, tenant, input, dsn)
	verifyCSVImportSession(t, ctx, cfg, admin, revoked, metaURL, dataURL, schema)
}

func publishCSVImportSource(t *testing.T, ctx context.Context, cfg data.Config, admin *publicSecurityHTTP,
	dataURL string, publish func(c.Definition) c.CurrentDefinition, tenant string, input c.DataSourceInput, dsn string) c.CurrentDefinition {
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
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "CSV mapped import " + table, Schema: &c.Schema{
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
	return schema
}

func verifyMultiSourceCSV(t *testing.T, ctx context.Context, cfg data.Config, admin *publicSecurityHTTP, dataURL string,
	managed, first, second c.CurrentDefinition) {
	t.Helper()
	row := func(d c.CurrentDefinition, value string) []c.TransactionOperation {
		raw, _ := json.Marshal(value)
		return []c.TransactionOperation{{SchemaID: d.Definition.ID, SchemaETag: d.ETag, Operation: "create", ClientKey: "1", Values: map[string]json.RawMessage{d.Definition.Schema.Properties[0].ID: raw}}}
	}
	input := c.CSVImportRequest{SchemaID: managed.Definition.ID, ETag: managed.ETag, MultiSource: true, Chunks: [][]c.TransactionOperation{row(managed, "platform"), row(first, "first"), row(second, "second"), row(second, "second")}}
	id := c.NewID()
	base := dataURL + "/data/csv-imports"
	headers := map[string]string{"Idempotency-Key": id}
	admin.request("POST", base, input, headers, 202, nil)
	t.Cleanup(func() {
		for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			_, err := cfg.Engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", managed.Definition.TenantID)
			if err != nil {
				t.Error(err)
			}
		}
	})
	for _, model := range []c.CurrentDefinition{managed, first, second} {
		var list []c.CSVImportSummary
		admin.request("GET", base+"?schemaId="+model.Definition.ID, nil, nil, 200, &list)
		if len(list) != 1 || list[0].ID != id {
			t.Fatal("missing multi-source job in model list")
		}
	}
	var status c.CSVImportStatus
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); data.RunCSVImportWorker(worker, cfg) }()
	defer func() { stop(); <-done }()
	wait := func(want string) {
		for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); {
			admin.request("GET", base+"/"+id, nil, nil, 200, &status)
			if status.Status == want {
				return
			}
			if status.Status != "queued" {
				t.Fatalf("wanted %s, got %+v", want, status)
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s", want)
	}
	wait("failed")
	if status.Completed != 3 || status.Error == nil || status.Error.Code != "constraint_conflict" {
		t.Fatalf("unexpected checkpoint: %+v", status)
	}
	// Rewind only the isolated platform checkpoint. The third block really
	// committed on the second source. Pausing must find that source's receipt.
	raw, err := json.Marshal(input.Chunks[2])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	_, err = cfg.Engine.DB().ExecContext(ctx, `UPDATE af_data_csv_imports SET next_chunk=2,status='pausing',error_json=NULL,mapped_pending=?
 WHERE tenant_id=? AND id=? AND status='failed' AND next_chunk=3`, hex.EncodeToString(sum[:]), managed.Definition.TenantID, id)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		admin.request("GET", base+"/"+id, nil, nil, 200, &status)
		if status.Status == "paused" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if status.Status != "paused" || status.Completed != 3 {
		t.Fatalf("wrong cross-source recovery: %+v", status)
	}
	admin.request("PUT", base+"/"+id+"/pause", c.CSVImportPause{ControlRevision: status.ControlRevision}, nil, 200, nil)
	wait("failed")
	repairPath := base + "/" + id + "/failed-chunk"
	var repair c.CSVImportRepair
	admin.request("GET", repairPath, nil, nil, 200, &repair)
	if repair.SchemaID != second.Definition.ID || repair.ETag != second.ETag {
		t.Fatal("repair points to wrong target")
	}
	admin.request("PUT", repairPath, c.CSVImportCorrection{Revision: repair.Revision, Chunk: row(first, "wrong")}, nil, 422, nil)
	admin.request("PUT", repairPath, c.CSVImportCorrection{Revision: repair.Revision, Chunk: row(second, "repaired")}, nil, 200, nil)
	wait("succeeded")
	admin.request("POST", base, input, headers, 202, &status)
	if status.Completed != 4 || status.Status != "succeeded" {
		t.Fatal("multi-source replay did not preserve checkpoint")
	}
	for i, d := range []c.CurrentDefinition{managed, first, second} {
		var result c.QueryResult
		admin.request("POST", dataURL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: d.Definition.ID}, Select: []string{d.Definition.Schema.Properties[0].ID}, Page: c.Page{Limit: 10}}, nil, 200, &result)
		if len(result.Data) != []int{1, 1, 2}[i] {
			t.Fatalf("incorrect target %d row count", i)
		}
	}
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
