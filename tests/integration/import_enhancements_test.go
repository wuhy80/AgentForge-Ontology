package integration_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

type importTestPreview struct {
	SchemaID   string   `json:"schemaId"`
	SchemaETag string   `json:"schemaEtag"`
	SheetNames []string `json:"sheetNames"`
	SheetName  string   `json:"sheetName"`
	Headers    []string `json:"headers"`
	Rows       []struct {
		RowNumber int      `json:"rowNumber"`
		Cells     []string `json:"cells"`
	} `json:"rows"`
	Fields []c.Property `json:"fields"`
	Issues []struct {
		RowNumber int    `json:"rowNumber"`
		Column    int    `json:"column"`
		Code      string `json:"code"`
	} `json:"issues"`
}

type importTestMatches struct {
	SchemaID string `json:"schemaId"`
	FieldID  string `json:"fieldId"`
	Matches  []struct {
		Index  int    `json:"index"`
		Status string `json:"status"`
		ID     string `json:"id"`
	} `json:"matches"`
}

// Small OOXML fixture preserves numeric source text without using a workbook
// implementation to generate the same values the parser is expected to read.
func importTestWorkbook(t *testing.T, formula bool) []byte {
	return importTestWorkbookWithSheet(t, formula, "")
}

func importTestWorkbookWithSheet(t *testing.T, formula bool, sheet string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	files := map[string]string{
		"[Content_Types].xml":        `<?xml version="1.0"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/><Override PartName="/xl/worksheets/sheet2.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/></Types>`,
		"_rels/.rels":                `<?xml version="1.0"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`,
		"xl/workbook.xml":            `<?xml version="1.0"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="首页" sheetId="1" r:id="rId1"/><sheet name="业务数据" sheetId="2" r:id="rId2"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>标题</t></is></c></row><row r="2"><c r="A2" t="inlineStr"><is><t>首页样例</t></is></c></row></sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml":   `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row r="1"><c r="A1" t="inlineStr"><is><t>标题</t></is></c><c r="B1" t="inlineStr"><is><t>金额</t></is></c></row><row r="2"><c r="A2" t="inlineStr"><is><t>精确值</t></is></c><c r="B2"><v>9007199254740993.001</v></c></row><row r="4"><c r="A4" t="inlineStr"><is><t>公式单元格</t></is></c><c r="B4"><f>SUM(B2,B3)</f><v>9007199254740993.001</v></c></row></sheetData></worksheet>`,
	}
	if sheet != "" {
		// The browser fixture starts on a cover sheet with no data rows.
		files["xl/worksheets/sheet1.xml"] = `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData/></worksheet>`
		files["xl/worksheets/sheet2.xml"] = sheet
	} else if !formula {
		name := "xl/worksheets/sheet2.xml"
		files[name] = strings.Replace(files[name],
			`<row r="4"><c r="A4" t="inlineStr"><is><t>公式单元格</t></is></c><c r="B4"><f>SUM(B2,B3)</f><v>9007199254740993.001</v></c></row>`,
			`<row r="3"><c r="A3" t="inlineStr"><is><t>第二条记录</t></is></c><c r="B3"><v>42.020</v></c></row>`, 1)
	}
	for name, content := range files {
		part, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func verifyImportEnhancements(t *testing.T, ctx context.Context, cfg data.Config, admin, foreign *publicSecurityHTTP, metaURL, dataURL, tenant, password string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	title, amount, scope, secret := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "导入增强对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: title, Name: "标题", DataType: "string", Required: true}, {ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 3, Nullable: true},
		{ID: scope, Name: "范围", DataType: "string", Required: true}, {ID: secret, Name: "私有备注", DataType: "string", Nullable: true},
	}, Indexes: []c.Index{{ID: c.NewID(), Name: "标题唯一", Unique: true, FieldIDs: []string{title}}}}})
	code, targetScope, targetSecret := c.NewID(), c.NewID(), c.NewID()
	target := publish(c.Definition{Kind: c.KindSchema, Name: "导入关联字典", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: code, Name: "业务编码", DataType: "string", Required: true}, {ID: targetScope, Name: "范围", DataType: "string", Required: true}, {ID: targetSecret, Name: "内部标记", DataType: "string", Nullable: true},
	}}})
	link := publish(c.Definition{Kind: c.KindLink, Name: "导入对象关联", Link: &c.Link{SourceSchemaID: model.Definition.ID, TargetSchemaID: target.Definition.ID, ForwardName: "归属字典", ReverseName: "关联导入对象", Cardinality: "N:1", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	var targetRow c.Instance
	for _, item := range []struct{ code, scope string }{{"唯一编码", "public"}, {"重复编码", "public"}, {"重复编码", "public"}, {"隐藏编码", "private"}} {
		var row c.Instance
		admin.request("POST", dataURL+"/data/schemas/"+target.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{code: raw(item.code), targetScope: raw(item.scope)}}, nil, 201, &row)
		if item.code == "唯一编码" {
			targetRow = row
		}
	}
	var role c.Role
	admin.request("POST", metaURL+"/metadata/admin/roles", c.RoleInput{Name: "导入增强角色"}, nil, 201, &role)
	admin.request("POST", metaURL+"/metadata/admin/users", c.UserInput{Username: "import-enhanced", DisplayName: "导入测试者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", metaURL+"/metadata/admin/policy", nil, nil, 200, &policy)
	grants := []c.PermissionRule{}
	for _, operation := range []string{"instance.create", "instance.read", "instance.query"} {
		grants = append(grants, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: model.Definition.ID, ReadFields: []string{title, amount, scope}, WriteFields: []string{title, amount, scope}, RowFilter: &c.Expression{Op: "eq", Field: scope, Value: raw("public")}})
	}
	for _, operation := range []string{"instance.read", "instance.query"} {
		grants = append(grants, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: target.Definition.ID, ReadFields: []string{code, targetScope}, RowFilter: &c.Expression{Op: "eq", Field: targetScope, Value: raw("public")}})
	}
	grants = append(grants, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "link.create", ResourceID: link.Definition.ID})
	policy.Current.Rules = append(policy.Current.Rules, grants...)
	savePolicy := func() {
		headers := admin.request("PUT", metaURL+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": `"` + policy.ETag + `"`}, 200, nil)
		admin.request("POST", metaURL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin.request("GET", metaURL+"/metadata/admin/policy", nil, nil, 200, &policy)
	}
	savePolicy()
	reader := login(tenant, "import-enhanced")
	reader.t = t
	previewURL := dataURL + "/data/schemas/" + model.Definition.ID + "/import-preview"
	headers := map[string]string{"If-Match": `"` + model.ETag + `"`, "Content-Type": "text/csv; charset=utf-8"}
	var csv importTestPreview
	reader.rawRequest("POST", previewURL+"?format=csv", strings.NewReader("标题,金额,范围\r\n来自CSV,9007199254740993.001,public\r\n"), headers, 200, &csv)
	if csv.SchemaID != model.Definition.ID || len(csv.Rows) != 1 || csv.Rows[0].RowNumber != 2 || csv.Rows[0].Cells[1] != "9007199254740993.001" || slices.ContainsFunc(csv.Fields, func(field c.Property) bool { return field.ID == secret }) {
		t.Fatal("CSV preview lost exact data, source row number or field scope")
	}
	reader.rawRequest("POST", previewURL+"?format=csv", strings.NewReader("标题\n内容"), map[string]string{"If-Match": `"stale"`, "Content-Type": "text/csv"}, 412, nil)
	withoutCSRF := *reader
	withoutCSRF.csrf = ""
	withoutCSRF.rawRequest("POST", previewURL+"?format=csv", strings.NewReader("标题\n内容"), headers, 403, nil)
	foreign.rawRequest("POST", previewURL+"?format=csv", strings.NewReader("标题\n内容"), headers, 404, nil)
	book := importTestWorkbook(t, true)
	var xlsx importTestPreview
	reader.rawRequest("POST", previewURL+"?format=xlsx&sheet="+"%E4%B8%9A%E5%8A%A1%E6%95%B0%E6%8D%AE", bytes.NewReader(book), map[string]string{"If-Match": `"` + model.ETag + `"`, "Content-Type": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"}, 200, &xlsx)
	if len(xlsx.SheetNames) != 2 || xlsx.SheetName != "业务数据" || len(xlsx.Rows) < 2 || xlsx.Rows[0].Cells[1] != "9007199254740993.001" || !slices.ContainsFunc(xlsx.Issues, func(issue struct {
		RowNumber int    `json:"rowNumber"`
		Column    int    `json:"column"`
		Code      string `json:"code"`
	}) bool {
		return issue.RowNumber == 4 && issue.Column == 2
	}) {
		t.Fatal("XLSX preview lost original precision, sheet selection or formula location")
	}
	matchURL := dataURL + "/data/schemas/" + target.Definition.ID + "/import-match"
	var found importTestMatches
	reader.request("POST", matchURL, map[string]any{"fieldId": code, "values": []string{"唯一编码", "缺失编码", "重复编码", "隐藏编码"}}, nil, 200, &found)
	if len(found.Matches) != 4 || found.Matches[0].Status != "matched" || found.Matches[0].ID != targetRow.ID || found.Matches[1].Status != "not_found" || found.Matches[2].Status != "ambiguous" || found.Matches[2].ID != "" || found.Matches[3].Status != "not_found" {
		t.Fatal("import match leaked a hidden candidate or chose an ambiguous target")
	}
	reader.request("POST", matchURL, map[string]any{"fieldId": targetSecret, "values": []string{"x"}}, nil, 403, nil)
	foreign.request("POST", matchURL, map[string]any{"fieldId": code, "values": []string{"唯一编码"}}, nil, 404, nil)
	verifyImportLinkJobs(t, ctx, cfg, admin, reader, foreign, dataURL, model, targetRow, link, title, amount, scope, code)
	policy.Current.Rules = slices.DeleteFunc(policy.Current.Rules, func(rule c.PermissionRule) bool { return rule.RoleID == role.ID })
	savePolicy()
	revoked := login(tenant, "import-enhanced")
	revoked.t = t
	revoked.request("POST", matchURL, map[string]any{"fieldId": code, "values": []string{"唯一编码"}}, nil, 403, nil)
	revoked.rawRequest("POST", previewURL+"?format=csv", strings.NewReader("标题\n内容"), headers, 403, nil)
}

func verifyXLSXCLI(t *testing.T, ctx context.Context, cfg data.Config, accounts *identity.Store, admin *publicSecurityHTTP,
	meta, records *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition, python string) {
	t.Helper()
	title, amount := c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "工作簿命令行验收", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: title, Name: "标题", DataType: "string", Required: true},
			{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 3, Required: true},
		},
	}})
	gateway := startPythonCLIGateway(t, accounts, meta, records)
	folder := t.TempDir()
	certificate := savePythonCLICertificate(t, folder, gateway)
	mapping := filepath.Join(folder, "mapping.json")
	invalid := filepath.Join(folder, "invalid.xlsx")
	valid := filepath.Join(folder, "valid.xlsx")
	mappingBody, _ := json.Marshal(map[string]string{"标题": title, "金额": amount})
	for path, content := range map[string][]byte{
		mapping: mappingBody, invalid: importTestWorkbook(t, true), valid: importTestWorkbook(t, false),
	} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	jobID := c.NewID()
	t.Cleanup(func() {
		for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
			if _, err := cfg.Engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", tenant); err != nil {
				t.Error("clean isolated XLSX CLI task")
			}
		}
	})
	run := func(workbook string) (string, error) {
		return runPythonCLI(ctx, python, "tools.csv_import", certificate, password, "--url", gateway.URL, "--tenant", tenant,
			"--username", "admin", "--schema", model.Definition.ID, "--xlsx", workbook,
			"--sheet", "业务数据", "--mapping", mapping, "--submit", jobID)
	}
	if output, err := run(invalid); err == nil || !strings.Contains(output, "第 4 行、第 2 列") {
		t.Fatalf("XLSX CLI failed to block the formula with its original location: %s", output)
	}
	path := records.URL + "/data/csv-imports/" + jobID
	admin.request("GET", path, nil, nil, 404, nil)
	if output, err := run(valid); err != nil {
		t.Fatalf("XLSX CLI submission failed: %s", output)
	}
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); data.RunCSVImportWorker(worker, cfg) }()
	defer func() { stop(); <-done }()
	var job c.CSVImportStatus
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		admin.request("GET", path, nil, nil, 200, &job)
		if job.Status != "queued" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if job.Status != "succeeded" || job.Completed != 1 {
		t.Fatalf("XLSX CLI task did not commit: %s", job.Status)
	}
	if output, err := run(valid); err != nil {
		t.Fatalf("XLSX CLI replay failed: %s", output)
	}
	var result c.QueryResult
	admin.request("POST", records.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID},
		Select: []string{amount}, OrderBy: []c.Order{{Field: amount, Direction: "asc"}}, Page: c.Page{Limit: 10}}, nil, 200, &result)
	if len(result.Data) != 2 || string(result.Data[0].Values[amount]) != `"42.020"` || string(result.Data[1].Values[amount]) != `"9007199254740993.001"` {
		t.Fatal("XLSX CLI changed exact values or replay duplicated records")
	}
}

func startPythonCLIGateway(t *testing.T, accounts *identity.Store, meta, records *httptest.Server) *httptest.Server {
	t.Helper()
	return startFixtureGateway(t, accounts, meta, records, nil)
}

func startFixtureGateway(t *testing.T, accounts *identity.Store, meta, records *httptest.Server, web http.Handler) *httptest.Server {
	t.Helper()
	gateway := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if web != nil && !strings.HasPrefix(r.URL.Path, "/api/") {
			web.ServeHTTP(w, r)
			return
		}
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/api")
		switch {
		case strings.HasPrefix(r.URL.Path, "/metadata/"):
			meta.Config.Handler.ServeHTTP(w, r)
		case records != nil && strings.HasPrefix(r.URL.Path, "/data/"):
			records.Config.Handler.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	origin := "https://" + gateway.Listener.Addr().String()
	if err := accounts.ConfigureAdditionalOrigins(origin); err != nil {
		gateway.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		gateway.Close()
		if err := accounts.ConfigureAdditionalOrigins(); err != nil {
			t.Error(err)
		}
	})
	gateway.StartTLS()
	return gateway
}

func savePythonCLICertificate(t *testing.T, folder string, gateway *httptest.Server) string {
	t.Helper()
	certificate := filepath.Join(folder, "gateway.pem")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certificate
}

func runPythonCLI(ctx context.Context, python, module, certificate, password string, args ...string) (string, error) {
	const invoke = "import getpass,runpy,sys; module=sys.argv.pop(1); getpass.getpass=lambda prompt:sys.stdin.readline().rstrip('\\n'); runpy.run_module(module,run_name='__main__')"
	cmd := exec.CommandContext(ctx, python, append([]string{"-c", invoke, module}, args...)...)
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+certificate, "PYTHONUTF8=1", "NO_PROXY=127.0.0.1")
	cmd.Stdin = strings.NewReader(password + "\n")
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func verifyImportLinkJobs(t *testing.T, ctx context.Context, cfg data.Config, admin, reader, foreign *publicSecurityHTTP, base string,
	model c.CurrentDefinition, target c.Instance, link c.CurrentDefinition, title, amount, scope, targetCode string) {
	t.Helper()
	path := base + "/data/csv-imports"
	makeChunk := func(name, key string) []c.TransactionOperation {
		return []c.TransactionOperation{{SchemaID: model.Definition.ID, SchemaETag: model.ETag, Operation: "create", ClientKey: key, Values: map[string]json.RawMessage{title: raw(name), amount: raw("9007199254740993.001"), scope: raw("public")}}}
	}
	makeLinks := func(key string) []c.TransactionLinkCreate {
		return []c.TransactionLinkCreate{{LinkID: link.Definition.ID, ClientKey: "relation-" + key, Source: c.TransactionEndpoint{ClientKey: key}, Target: c.TransactionEndpoint{ID: target.ID}}}
	}
	jobID := c.NewID()
	jobIDs := []string{jobID}
	t.Cleanup(func() {
		for _, id := range jobIDs {
			if _, err := cfg.Engine.DB().Exec("DELETE FROM af_data_csv_imports WHERE tenant_id=? AND id=?", model.Definition.TenantID, id); err != nil {
				t.Error(err)
			}
		}
	})
	input := map[string]any{"schemaId": model.Definition.ID, "schemaEtag": model.ETag, "chunks": [][]c.TransactionOperation{makeChunk("已导入", "row-1"), makeChunk("已导入", "row-2")}, "links": [][]c.TransactionLinkCreate{makeLinks("row-1"), makeLinks("row-2")}}
	reader.request("POST", path, input, map[string]string{"Idempotency-Key": jobID}, 202, nil)
	reader.request("POST", path, input, map[string]string{"Idempotency-Key": jobID}, 202, nil)
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); data.RunCSVImportWorker(worker, cfg) }()
	defer func() { stop(); <-done }()
	wait := func(state string) c.CSVImportStatus {
		t.Helper()
		for deadline := time.Now().Add(18 * time.Second); time.Now().Before(deadline); {
			var job c.CSVImportStatus
			reader.request("GET", path+"/"+jobID, nil, nil, 200, &job)
			if job.Status == state {
				return job
			}
			if job.Status != "queued" {
				if job.Error != nil {
					t.Fatalf("unexpected import state: %s, code: %s, client key: %s", job.Status, job.Error.Code, job.Error.ClientKey)
				}
				t.Fatalf("unexpected import state: %s", job.Status)
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("import worker did not reach expected state")
		return c.CSVImportStatus{}
	}
	failed := wait("failed")
	if failed.Completed != 1 || failed.Error == nil {
		t.Fatal("failed second block changed committed progress")
	}
	var rows c.QueryResult
	admin.request("POST", base+"/data/query", c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID}, Select: []string{title, amount}, Page: c.Page{Limit: 20}}, nil, 200, &rows)
	if len(rows.Data) != 1 || string(rows.Data[0].Values[amount]) != `"9007199254740993.001"` {
		t.Fatal("atomic import created an extra object or changed precision")
	}
	var related c.QueryResult
	query := c.QuerySpec{From: c.Source{SchemaID: target.SchemaID}, Select: []string{targetCode}, Via: &c.LinkTraversal{LinkID: link.Definition.ID, Direction: "out", InstanceID: rows.Data[0].ID}, Page: c.Page{Limit: 10}}
	// The traversal projects a safe target field through the existing endpoint;
	// only its ID is needed to prove the persisted edge follows the object.
	admin.request("POST", base+"/data/query", query, nil, 200, &related)
	if len(related.Data) != 1 || related.Data[0].ID != target.ID {
		t.Fatal("import object and managed relation were not committed together")
	}
	var repair map[string]json.RawMessage
	reader.request("GET", path+"/"+jobID+"/failed-chunk", nil, nil, 200, &repair)
	foreign.request("GET", path+"/"+jobID+"/failed-chunk", nil, nil, 404, nil)
	var links []c.TransactionLinkCreate
	if json.Unmarshal(repair["links"], &links) != nil || len(links) != 1 || links[0].Target.ID != target.ID {
		t.Fatal("repair omitted the original fixed relation intent")
	}
	reader.request("PUT", path+"/"+jobID+"/failed-chunk", map[string]any{"revision": failed.Revision, "chunk": makeChunk("已修正", "row-2"), "links": makeLinks("row-2")}, nil, 200, nil)
	finished := wait("succeeded")
	if finished.Completed != 2 {
		t.Fatal("corrected import did not finish both blocks")
	}
	reader.request("POST", path, input, map[string]string{"Idempotency-Key": jobID}, 202, nil)
	admin.request("POST", base+"/data/query", c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID}, Select: []string{title}, Page: c.Page{Limit: 20}}, nil, 200, &rows)
	if len(rows.Data) != 2 {
		t.Fatal("same import intent replay duplicated objects")
	}
	// A skipped object must remove its dependent edge from the same retained
	// plan. The other object/edge can then commit once after the rollback.
	jobID = c.NewID()
	jobIDs = append(jobIDs, jobID)
	withSkip := map[string]any{"schemaId": model.Definition.ID, "schemaEtag": model.ETag,
		"chunks": [][]c.TransactionOperation{{makeChunk("跳行后保留", "row-3")[0], makeChunk("已导入", "row-4")[0]}},
		"links":  [][]c.TransactionLinkCreate{{makeLinks("row-3")[0], makeLinks("row-4")[0]}},
	}
	reader.request("POST", path, withSkip, map[string]string{"Idempotency-Key": jobID}, 202, nil)
	failed = wait("failed")
	if failed.Completed != 0 {
		t.Fatal("failed block partially imported an object")
	}
	reader.request("PUT", path+"/"+jobID+"/failed-chunk", c.CSVImportCorrection{Revision: failed.Revision, SkipClientKeys: []string{"row-4"}}, nil, 200, nil)
	finished = wait("succeeded")
	if finished.SkippedRows != 1 {
		t.Fatal("skipped import row was not recorded")
	}
	admin.request("POST", base+"/data/query", c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID}, Select: []string{title}, Page: c.Page{Limit: 20}}, nil, 200, &rows)
	if len(rows.Data) != 3 {
		t.Fatal("skipping an invalid object also lost a valid row or replayed the old block")
	}
	for _, row := range rows.Data {
		if string(row.Values[title]) != `"跳行后保留"` {
			continue
		}
		query.Via.InstanceID = row.ID
		admin.request("POST", base+"/data/query", query, nil, 200, &related)
		if len(related.Data) != 1 || related.Data[0].ID != target.ID {
			t.Fatal("skip lost the surviving object's relation")
		}
	}
}
