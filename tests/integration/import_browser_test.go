package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func verifyImportBrowser(t *testing.T, ctx context.Context, cfg data.Config, admin *publicSecurityHTTP, accounts *identity.Store,
	meta, records *httptest.Server, tenant, password string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	web := filepath.Join("..", "..", "apps", "web")
	dist := filepath.Join(web, "dist")
	if _, err := os.Stat(filepath.Join(dist, "index.html")); err != nil {
		t.Fatal("build apps/web before running the browser test")
	}
	title, amount, code := c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "工作表导入对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: title, Name: "标题", DataType: "string", Required: true},
		{ID: amount, Name: "金额", DataType: "decimal", Precision: 24, Scale: 3, Required: true},
	}}})
	target := publish(c.Definition{Kind: c.KindSchema, Name: "工作表关联字典", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: code, Name: "编码", DataType: "string", Required: true},
	}}})
	link := publish(c.Definition{Kind: c.KindLink, Name: "工作表对象归属", Link: &c.Link{SourceSchemaID: model.Definition.ID, TargetSchemaID: target.Definition.ID, ForwardName: "对应字典", ReverseName: "对应对象", Cardinality: "N:1", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
	var unique c.Instance
	for _, value := range []string{"重复", "重复", "唯一"} {
		var row c.Instance
		admin.request("POST", records.URL+"/data/schemas/"+target.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{code: raw(value)}}, nil, 201, &row)
		if value == "唯一" {
			unique = row
		}
	}
	book := importTestWorkbookWithSheet(t, false, `<?xml version="1.0"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>
<row r="1"><c r="A1" t="inlineStr"><is><t>外部标题</t></is></c><c r="B1" t="inlineStr"><is><t>金额</t></is></c><c r="C1" t="inlineStr"><is><t>字典</t></is></c></row>
<row r="2"><c r="A2" t="inlineStr"><is><t>浏览器精确值</t></is></c><c r="B2"><v>9007199254740993.001</v></c><c r="C2" t="inlineStr"><is><t>重复</t></is></c></row>
</sheetData></worksheet>`)
	gateway := startFixtureGateway(t, accounts, meta, records, http.FileServer(http.Dir(dist)))
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); data.RunCSVImportWorker(worker, cfg) }()
	defer func() { stop(); <-done }()
	t.Cleanup(func() {
		if _, err := cfg.Engine.DB().Exec("DELETE FROM af_data_csv_imports WHERE tenant_id=? AND schema_id=?", tenant, model.Definition.ID); err != nil {
			t.Error("clean browser import task")
		}
	})
	browserCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(browserCtx, "node", filepath.Join(web, "e2e", "import-browser.mjs"))
	var input bytes.Buffer
	if err := json.NewEncoder(&input).Encode(map[string]any{
		"origin": gateway.URL, "tenant": tenant, "password": password, "workbook": book,
		"category": model.Definition.CategoryID, "model": model.Definition.ID, "title": title, "amount": amount,
		"link": link.Definition.ID, "code": code, "target": unique.ID,
	}); err != nil {
		t.Fatal("encode browser import fixture")
	}
	cmd.Stdin = &input
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "SYSTEMROOT", "WINDIR", "PATH", "PATHEXT", "TEMP", "TMP", "LOCALAPPDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "USERPROFILE":
			cmd.Env = append(cmd.Env, entry)
		}
	}
	if output, err := cmd.Output(); err != nil {
		t.Fatalf("browser import failed at %s (%v)", output, err)
	}
	var jobs []c.CSVImportSummary
	admin.request("GET", records.URL+"/data/csv-imports?schemaId="+model.Definition.ID, nil, nil, 200, &jobs)
	if len(jobs) != 1 || jobs[0].SchemaID != model.Definition.ID || jobs[0].Status != "succeeded" || jobs[0].Completed != 1 || jobs[0].Total != 1 || jobs[0].SkippedRows != 0 {
		t.Fatal("lost acknowledgement did not recover one complete task")
	}
	var rows, related c.QueryResult
	admin.request("POST", records.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID}, Select: []string{title, amount}, Page: c.Page{Limit: 10}}, nil, 200, &rows)
	if len(rows.Data) != 1 || string(rows.Data[0].Values[title]) != `"浏览器精确值"` || string(rows.Data[0].Values[amount]) != `"9007199254740993.001"` {
		t.Fatal("wrong sheet, lost precision or repeated object creation")
	}
	admin.request("POST", records.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: target.Definition.ID}, Select: []string{code},
		Via: &c.LinkTraversal{LinkID: link.Definition.ID, Direction: "out", InstanceID: rows.Data[0].ID}, Page: c.Page{Limit: 10}}, nil, 200, &related)
	if len(related.Data) != 1 || related.Data[0].ID != unique.ID {
		t.Fatal("expected exactly one link to the corrected match")
	}
}
