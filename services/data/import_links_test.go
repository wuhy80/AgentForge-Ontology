package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLImportMatchExactAndAmbiguous(t *testing.T) {
	f := newMutationFixture(t, func(d *c.Definition) { d.Schema.Properties[1].Precision = 24 })
	a := createQualityRecord(t, f, "A", "D1", "9007199254740993.001")
	createQualityRecord(t, f, "B", "D1", "9007199254740993.002")
	call := func(input c.ImportMatchRequest, want int) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/data/schemas/"+f.current.Definition.ID+"/import-match", bytes.NewReader(mustMutationJSON(t, input)))
		r.SetPathValue("schemaId", f.current.Definition.ID)
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		w := httptest.NewRecorder()
		f.core.importMatchHTTP(w, r)
		if w.Code != want {
			t.Fatalf("match: %d want %d: %s", w.Code, want, w.Body)
		}
		return w
	}
	result := mutationDecode[c.ImportMatchResult](t, call(c.ImportMatchRequest{FieldID: testFieldPrice, Values: []json.RawMessage{raw("9007199254740993.001"), raw("0.000")}}, 200))
	if result.Matches[0].Status != "matched" || result.Matches[0].ID != a.ID || result.Matches[1].Status != "not_found" || result.Matches[1].ID != "" {
		t.Fatalf("exact match failed: %+v", result)
	}
	result = mutationDecode[c.ImportMatchResult](t, call(c.ImportMatchRequest{FieldID: testFieldDept, Values: []json.RawMessage{raw("D1")}}, 200))
	if result.Matches[0].Status != "ambiguous" || result.Matches[0].ID != "" {
		t.Fatal("ambiguous match returned one arbitrary identity")
	}
	f.policy["instance.query"] = c.Decision{Allow: true, State: "one", ReadFields: []string{"*"}, RowFilter: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("A")}}
	result = mutationDecode[c.ImportMatchResult](t, call(c.ImportMatchRequest{FieldID: testFieldDept, Values: []json.RawMessage{raw("D1")}}, 200))
	if result.Matches[0].Status != "matched" || result.Matches[0].ID != a.ID {
		t.Fatal("hidden candidates entered ambiguity calculation")
	}
	f.policy["instance.query"] = c.Decision{Allow: true, State: "column", ReadFields: []string{testFieldCode}}
	call(c.ImportMatchRequest{FieldID: testFieldDept, Values: []json.RawMessage{raw("D1")}}, 403)
}

func TestMappedImportMatchExactIdentity(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			dsn := os.Getenv("MYSQL_SOURCE_TEST_DSN")
			if driver == "postgresql" {
				dsn = os.Getenv("POSTGRES_SOURCE_TEST_DSN")
			}
			f := newMappedSourcePair(t, driver, dsn, driver, dsn)
			table := "import_match_" + strings.ReplaceAll(c.NewID(), "-", "")
			f.createTable(0, table, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,amount DECIMAL(24,3),PRIMARY KEY(tenant,id)")
			f.exec(0, "INSERT INTO "+f.qualified(0, table)+" (tenant,id,amount) VALUES (?,?,?),(?,?,?)", f.tenant, "9007199254740993", "9007199254740993.001", f.tenant, "9007199254740994", "9007199254740993.002")
			source := f.sources[0]
			namespace, _ := sourceNamespace(source, "")
			field := c.NewID()
			d := c.Definition{ID: c.NewID(), TenantID: f.tenant, Kind: c.KindSchema, Name: "关联匹配对象", Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Namespace: namespace, Table: table, IDColumn: "id", TenantColumn: "tenant"}, Properties: []c.Property{{ID: field, Name: "金额", DataType: "decimal", Precision: 24, Scale: 3, Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "amount"}}}}}
			publishRowDefinition(t, f, d)
			response := f.request("POST", "/data/schemas/"+d.ID+"/import-match", c.ImportMatchRequest{FieldID: field, Values: []json.RawMessage{raw("9007199254740993.001")}}, false)
			if response.Code != 200 {
				t.Fatalf("mapped match: %d %s", response.Code, response.Body)
			}
			result := mutationDecode[c.ImportMatchResult](t, response)
			if len(result.Matches) != 1 || result.Matches[0].ID != "9007199254740993" {
				t.Fatalf("mapped identity precision lost: %+v", result)
			}
		})
	}
}

type importLinkFixture struct {
	*transactionFixture
	link   c.CurrentDefinition
	worker *handler
	api    http.Handler
}

func newImportLinkFixture(t *testing.T, cardinality string) *importLinkFixture {
	t.Helper()
	f, link := newTransactionLinkSQLFixture(t, cardinality)
	return configureImportLinkFixture(t, f, link)
}

func configureImportLinkFixture(t *testing.T, f *transactionFixture, link c.CurrentDefinition) *importLinkFixture {
	t.Helper()
	cfg := f.core.cfg
	cfg.ImportAndSnapshotTenantID = f.p.TenantID
	cfg.SessionChecker = csvTestSessionChecker(func(_ context.Context, input c.SessionCheck) (c.Session, error) {
		return c.Session{User: c.User{ID: f.p.Subject, TenantID: f.p.TenantID, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	t.Cleanup(func() {
		for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			_, _ = f.engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", f.p.TenantID)
		}
	})
	return &importLinkFixture{transactionFixture: f, link: link, worker: &handler{cfg: cfg, client: f.core.client}, api: NewHandler(cfg)}
}

func TestMySQLCSVImportLinksTemporalRepairAndReplay(t *testing.T) {
	base := newTransactionFixture(t)
	f := configureImportLinkFixture(t, base, temporalTestLink(t, base, "1:1"))
	old := f.create("MASTER")
	first := f.edge("edge-first", "first", old.ID)
	first.ValidFrom, first.ValidTo = "2020-01-01T08:00:00+08:00", "2020-02-01T00:00:00.000001Z"
	second := f.edge("edge-second", "second", old.ID)
	second.ValidFrom = "2020-02-01T00:00:00Z"
	input := c.CSVImportRequest{SchemaID: f.second.Definition.ID, ETag: f.second.ETag,
		Chunks: [][]c.TransactionOperation{{f.row("first", "FIRST")}, {f.row("second", "SECOND")}},
		Links:  [][]c.TransactionLinkCreate{{first}, {second}}}

	input.Links[0][0].ValidFrom = ""
	missing := f.call(t, "POST", "/data/csv-imports", c.NewID(), input, 422)
	if !strings.Contains(missing.Body.String(), "invalid_link_validity") {
		t.Fatal("missing validity was not rejected during task admission")
	}
	input.Links[0][0] = first
	id := c.NewID()
	path := "/data/csv-imports/" + id
	f.call(t, "POST", "/data/csv-imports", id, input, 202)
	f.process(t)
	before := transactionLinkCounts(t, base, f.link.Definition.ID)
	f.process(t)
	job := mutationDecode[c.CSVImportStatus](t, f.call(t, "GET", path, "", nil, 200))
	after := transactionLinkCounts(t, base, f.link.Definition.ID)
	if job.Status != "failed" || job.Completed != 1 || job.Error == nil || job.Error.Code != "link_interval_conflict" || after[1] != before[1] || after[2] != before[2] || after[4] != before[4] {
		t.Fatalf("overlap did not roll back the second chunk: %s, before %v, after %v", mustMutationJSON(t, job), before, after)
	}
	info := mutationDecode[c.CSVImportRepair](t, f.call(t, "GET", path+"/failed-chunk", "", nil, 200))
	if len(info.Links) != 1 || info.Links[0].ValidFrom != second.ValidFrom {
		t.Fatalf("repair lost validity: %+v", info)
	}
	second.ValidFrom = first.ValidTo
	corrected := []c.TransactionLinkCreate{second}
	f.call(t, "PUT", path+"/failed-chunk", "", c.CSVImportCorrection{Revision: info.Revision, Chunk: input.Chunks[1], Links: &corrected}, 200)
	f.process(t)
	job = mutationDecode[c.CSVImportStatus](t, f.call(t, "GET", path, "", nil, 200))
	if job.Status != "succeeded" || job.Completed != 2 {
		t.Fatalf("adjacent interval repair failed: %+v", job)
	}
	f.call(t, "POST", "/data/csv-imports", id, input, 202)
	f.process(t)
	list := "/data/links/" + f.link.Definition.ID + "/instances?direction=out&limit=10&instanceId=" + old.ID
	history := mutationDecode[temporalPage](t, f.call(t, "GET", list+"&allIntervals=true", "", nil, 200))
	current := mutationDecode[temporalPage](t, f.call(t, "GET", list, "", nil, 200))
	if len(history.Data) != 2 || len(current.Data) != 1 || current.Data[0].ValidFrom != second.ValidFrom || current.Data[0].ValidTo != "" {
		t.Fatalf("unexpected history or current interval after replay: %+v / %+v", history, current)
	}
	for _, edge := range history.Data {
		if edge.ID != current.Data[0].ID && (edge.ValidFrom != "2020-01-01T00:00:00.000000Z" || edge.ValidTo != first.ValidTo) {
			t.Fatalf("historical interval lost precision: %+v", edge)
		}
	}
}
func (f *importLinkFixture) call(t *testing.T, method, path, key string, body any, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader(mustMutationJSON(t, body)))
	r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
	r.Header.Set("Idempotency-Key", key)
	r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: strings.Repeat("a", 64)})
	w := httptest.NewRecorder()
	f.api.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s: %d want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w
}
func (f *importLinkFixture) row(key, code string) c.TransactionOperation {
	row := transactionCreate(f.second.Definition.ID, key, code)
	row.SchemaETag = f.second.ETag
	return row
}
func (f *importLinkFixture) edge(key, row, id string) c.TransactionLinkCreate {
	return c.TransactionLinkCreate{LinkID: f.link.Definition.ID, ClientKey: key, Source: c.TransactionEndpoint{ID: id}, Target: c.TransactionEndpoint{ClientKey: row}}
}
func (f *importLinkFixture) process(t *testing.T) {
	t.Helper()
	if _, err := f.engine.DB().Exec("UPDATE af_data_csv_imports SET retry_at='2000-01-01' WHERE tenant_id=? AND subject_id=? AND status='queued'", f.p.TenantID, f.p.Subject); err != nil {
		t.Fatal(err)
	}
	if err := f.worker.processCSVImport(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (f *importLinkFixture) checkStoredPlan(t *testing.T, id string, input c.CSVImportRequest, links [][]c.TransactionLinkCreate) {
	t.Helper()
	var target []byte
	var hash string
	if err := f.engine.DB().QueryRow("SELECT mapped_target,request_hash FROM af_data_csv_imports WHERE tenant_id=? AND id=?", f.p.TenantID, id).Scan(&target, &hash); err != nil {
		t.Fatal(err)
	}
	var plan csvTargetPlan
	if err := json.Unmarshal(target, &plan); err != nil {
		t.Fatal(err)
	}
	if hash != digest(input) || len(plan.Chunks) != len(input.Chunks) {
		t.Fatal("cleanup changed the original request identity or model directory")
	}
	for i, item := range plan.Chunks {
		if item.SchemaID != input.Chunks[i][0].SchemaID || item.ETag != input.Chunks[i][0].SchemaETag || item.Mapped != nil {
			t.Fatal("cleanup changed the stored chunk target")
		}
		if len(item.Links) != len(links[i]) || len(links[i]) > 0 && digest(item.Links) != digest(links[i]) {
			t.Fatalf("unexpected link plan in chunk %d: got %d, want %d", i, len(item.Links), len(links[i]))
		}
	}
}

func TestMySQLCSVImportLinksCommitRepairAndSkip(t *testing.T) {
	f := newImportLinkFixture(t, "1:N")
	existing := f.create("MASTER")
	rows := [][]c.TransactionOperation{{f.row("r1", "ONE")}, {f.row("r2", "ONE"), f.row("r3", "THREE")}}
	links := [][]c.TransactionLinkCreate{{f.edge("e1", "r1", existing.ID)}, {f.edge("e2", "r2", existing.ID), f.edge("e3", "r3", existing.ID)}}
	input := c.CSVImportRequest{SchemaID: f.second.Definition.ID, ETag: f.second.ETag, Chunks: rows, Links: links}
	id := c.NewID()
	path := "/data/csv-imports/" + id
	f.call(t, "POST", "/data/csv-imports", id, input, 202)
	f.call(t, "POST", "/data/csv-imports", id, input, 202)
	f.checkStoredPlan(t, id, input, links)
	f.process(t)
	f.checkStoredPlan(t, id, input, [][]c.TransactionLinkCreate{nil, links[1]})
	before := transactionLinkCounts(t, f.transactionFixture, f.link.Definition.ID)
	if before[4] != 1 {
		t.Fatalf("first chunk did not commit relation: %s", f.call(t, "GET", path, "", nil, 200).Body)
	}
	f.process(t)
	f.checkStoredPlan(t, id, input, [][]c.TransactionLinkCreate{nil, links[1]})
	job := mutationDecode[c.CSVImportStatus](t, f.call(t, "GET", path, "", nil, 200))
	if job.Status != "failed" || job.Completed != 1 || transactionLinkCounts(t, f.transactionFixture, f.link.Definition.ID)[4] != 1 {
		t.Fatalf("failed chunk committed relations: %+v", job)
	}
	info := mutationDecode[c.CSVImportRepair](t, f.call(t, "GET", path+"/failed-chunk", "", nil, 200))
	if len(info.Links) != 2 || len(info.ClientKeys) != 2 {
		t.Fatal("repair lost relationship intent")
	}
	rows[1][0] = f.row("r2", "TWO")
	f.call(t, "PUT", path+"/failed-chunk", "", c.CSVImportCorrection{Revision: info.Revision, Chunk: rows[1]}, 200)
	f.process(t)
	job = mutationDecode[c.CSVImportStatus](t, f.call(t, "GET", path, "", nil, 200))
	if job.Status != "succeeded" || transactionLinkCounts(t, f.transactionFixture, f.link.Definition.ID)[4] != 3 {
		t.Fatalf("repair did not preserve and commit relation intent: %+v", job)
	}
	// The original request is still a stable replay key after input cleanup.
	input.Chunks[1][0] = f.row("r2", "ONE")
	f.checkStoredPlan(t, id, input, make([][]c.TransactionLinkCreate, 2))
	f.process(t)
	if transactionLinkCounts(t, f.transactionFixture, f.link.Definition.ID)[4] != 3 {
		t.Fatal("worker replay duplicated relationships")
	}
	// A later failed block skips its bad row and its associated edge together.
	id = c.NewID()
	path = "/data/csv-imports/" + id
	input.Chunks = [][]c.TransactionOperation{{f.row("bad", "ONE"), f.row("good", "FOUR")}}
	input.Links = [][]c.TransactionLinkCreate{{f.edge("bad-edge", "bad", existing.ID), f.edge("good-edge", "good", existing.ID)}}
	f.call(t, "POST", "/data/csv-imports", id, input, 202)
	f.process(t)
	info = mutationDecode[c.CSVImportRepair](t, f.call(t, "GET", path+"/failed-chunk", "", nil, 200))
	f.call(t, "PUT", path+"/failed-chunk", "", c.CSVImportCorrection{Revision: info.Revision, SkipClientKeys: []string{"bad"}}, 200)
	f.process(t)
	job = mutationDecode[c.CSVImportStatus](t, f.call(t, "GET", path, "", nil, 200))
	if job.Status != "succeeded" || job.SkippedRows != 1 || transactionLinkCounts(t, f.transactionFixture, f.link.Definition.ID)[4] != 4 {
		t.Fatalf("skip did not remove matching edge: %+v", job)
	}
	f.checkStoredPlan(t, id, input, make([][]c.TransactionLinkCreate, 1))
}

func TestMySQLCSVImportLinksTerminalCleanup(t *testing.T) {
	f := newImportLinkFixture(t, "1:N")
	existing := f.create("MASTER")
	for _, finish := range []string{"cancel", "expire", "skip"} {
		t.Run(finish, func(t *testing.T) {
			input := c.CSVImportRequest{SchemaID: f.second.Definition.ID, ETag: f.second.ETag,
				Chunks: [][]c.TransactionOperation{{f.row("r1", finish+"-first")}, {f.row("r2", finish+"-first")}},
				Links:  [][]c.TransactionLinkCreate{{f.edge("e1", "r1", existing.ID)}, {f.edge("e2", "r2", existing.ID)}}}
			id := c.NewID()
			path := "/data/csv-imports/" + id
			f.call(t, "POST", "/data/csv-imports", id, input, 202)
			f.call(t, "PUT", path+"/pause", "", c.CSVImportPause{Paused: true}, 200)
			f.checkStoredPlan(t, id, input, input.Links)
			f.call(t, "PUT", path+"/pause", "", c.CSVImportPause{ControlRevision: 1}, 200)
			f.process(t)
			f.checkStoredPlan(t, id, input, [][]c.TransactionLinkCreate{nil, input.Links[1]})
			// Model a retained completed-chunk plan from an earlier worker.
			original, _ := json.Marshal(csvTargetPlan{Chunks: []csvChunkTarget{
				{SchemaID: input.SchemaID, ETag: input.ETag, Links: input.Links[0]},
				{SchemaID: input.SchemaID, ETag: input.ETag, Links: input.Links[1]},
			}})
			if _, err := f.engine.DB().Exec("UPDATE af_data_csv_imports SET mapped_target=? WHERE tenant_id=? AND id=?", original, f.p.TenantID, id); err != nil {
				t.Fatal(err)
			}
			want := "canceled"
			switch finish {
			case "cancel":
				f.call(t, "DELETE", path, "", nil, 200)
			case "expire":
				if _, err := f.engine.DB().Exec("UPDATE af_data_csv_imports SET expires_at='2000-01-01' WHERE tenant_id=? AND id=?", f.p.TenantID, id); err != nil {
					t.Fatal(err)
				}
				f.process(t)
				want = "expired"
			case "skip":
				f.process(t)
				info := mutationDecode[c.CSVImportRepair](t, f.call(t, "GET", path+"/failed-chunk", "", nil, 200))
				f.call(t, "PUT", path+"/failed-chunk", "", c.CSVImportCorrection{Revision: info.Revision, SkipClientKeys: []string{"r2"}}, 200)
				want = "succeeded"
			}
			job := mutationDecode[c.CSVImportStatus](t, f.call(t, "GET", path, "", nil, 200))
			if job.Status != want {
				t.Fatalf("got %s, want %s", job.Status, want)
			}
			f.checkStoredPlan(t, id, input, make([][]c.TransactionLinkCreate, 2))
			var cleared bool
			if err := f.engine.DB().QueryRow("SELECT chunk_data IS NULL AND fingerprint='' FROM af_data_csv_imports WHERE tenant_id=? AND id=?", f.p.TenantID, id).Scan(&cleared); err != nil || !cleared {
				t.Fatalf("terminal input not cleared: %v", err)
			}
		})
	}
}

func TestMySQLCSVImportLinksPermissionAndAtomicFailure(t *testing.T) {
	f := newImportLinkFixture(t, "1:1")
	existing := f.create("MASTER")
	input := c.CSVImportRequest{SchemaID: f.second.Definition.ID, ETag: f.second.ETag,
		Chunks: [][]c.TransactionOperation{{f.row("r1", "ONE"), f.row("r2", "TWO")}},
		Links:  [][]c.TransactionLinkCreate{{f.edge("e1", "r1", existing.ID), f.edge("e2", "r2", existing.ID)}}}
	id := c.NewID()
	path := "/data/csv-imports/" + id
	f.call(t, "POST", "/data/csv-imports", id, input, 202)
	before := transactionLinkCounts(t, f.transactionFixture, f.link.Definition.ID)
	f.process(t)
	job := mutationDecode[c.CSVImportStatus](t, f.call(t, "GET", path, "", nil, 200))
	after := transactionLinkCounts(t, f.transactionFixture, f.link.Definition.ID)
	if job.Status != "failed" || after[1] != before[1] || after[4] != 0 {
		t.Fatal("relation failure did not roll back newly created objects")
	}
	f.policy["link.create"] = c.Decision{}
	f.call(t, "GET", path+"/failed-chunk", "", nil, 403)
	id = c.NewID()
	f.call(t, "POST", "/data/csv-imports", id, input, 403)
}
