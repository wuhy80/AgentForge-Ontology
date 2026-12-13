package integration_test

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
)

// Read the published authoring source rather than copying examples into tests.
// Changing an example must change the actual input exercised by its backend.
func helpGuide(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "docs", "帮助", name+".md"))
	if err != nil {
		t.Fatalf("read help guide %s: %v", name, err)
	}
	return string(body)
}

func helpExampleMatch(t *testing.T, text, pattern string) string {
	t.Helper()
	matches := regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1)
	if len(matches) != 1 || len(matches[0]) != 2 {
		t.Fatalf("help example must have exactly one match for %s", pattern)
	}
	return matches[0][1]
}

func helpExampleBlock(t *testing.T, text, language string) string {
	t.Helper()
	return helpExampleMatch(t, text, "(?ms)^```"+regexp.QuoteMeta(language)+"\\r?\\n(.*?)^```[ \\t]*\\r?$")
}

func verifyHelpExamples(t *testing.T, ctx context.Context, cfg data.Config, admin *publicSecurityHTTP, base string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	gettingStarted := helpGuide(t, "getting-started")
	modelName := helpExampleMatch(t, gettingStarted, `新建“([^”]+)”`)
	fieldName := helpExampleMatch(t, gettingStarted, `文本属性“([^”]+)”`)
	firstTitle := helpExampleMatch(t, gettingStarted, `标题为“([^”]+)”`)
	fieldID := c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: modelName, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: fieldID, Name: fieldName, DataType: "string", Required: true}}}})
	var first c.Instance
	admin.request("POST", base+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{fieldID: raw(firstTitle)}}, nil, 201, &first)
	t.Run("OntologySQLFromGuide", func(t *testing.T) {
		browser := *admin
		browser.t = t
		statement := helpExampleBlock(t, helpGuide(t, "query"), "sql")
		input := c.OntologySQLRequest{Text: statement, DefaultCategoryID: model.Definition.CategoryID}
		var analysis c.OntologySQLAnalysis
		browser.request("POST", base+"/data/query/ontology-sql/analyze", input, nil, 200, &analysis)
		if !analysis.Ready || analysis.Query == nil || analysis.Query.From.SchemaID != model.Definition.ID {
			t.Fatal("help SQL did not analyze against the actual published model")
		}
		var result c.OntologySQLResult
		browser.request("POST", base+"/data/query/ontology-sql", input, nil, 200, &result)
		if len(result.Data) != 1 || result.Data[0].ID != first.ID || string(result.Data[0].Values[fieldID]) != string(raw(firstTitle)) {
			t.Fatal("help SQL did not return the record created by the getting-started guide")
		}
	})
	t.Run("CSVFromGuide", func(t *testing.T) {
		browser := *admin
		browser.t = t
		csvText := helpExampleBlock(t, helpGuide(t, "importing"), "csv")
		csvRows, err := csv.NewReader(strings.NewReader(csvText)).ReadAll()
		if err != nil || len(csvRows) != 3 || len(csvRows[0]) != 1 || csvRows[0][0] != fieldName {
			t.Fatal("help CSV no longer matches its documented one-column/two-record exercise")
		}
		var preview importTestPreview
		previewURL := base + "/data/schemas/" + model.Definition.ID + "/import-preview?format=csv"
		browser.rawRequest("POST", previewURL, strings.NewReader(csvText), map[string]string{"If-Match": strconv.Quote(model.ETag), "Content-Type": "text/csv; charset=utf-8"}, 200, &preview)
		if preview.SchemaID != model.Definition.ID || preview.SchemaETag != model.ETag || len(preview.Headers) != 1 || preview.Headers[0] != fieldName || len(preview.Rows) != 2 || len(preview.Issues) != 0 {
			t.Fatal("help CSV public preview did not preserve the documented rows and column")
		}
		operations := []c.TransactionOperation{}
		for i, row := range preview.Rows {
			if row.RowNumber != i+2 || len(row.Cells) != 1 || row.Cells[0] != csvRows[i+1][0] {
				t.Fatal("help CSV preview changed original row number or source text")
			}
			operations = append(operations, c.TransactionOperation{SchemaID: model.Definition.ID, SchemaETag: model.ETag, Operation: "create", ClientKey: "guide-row-" + strconv.Itoa(row.RowNumber), Values: map[string]json.RawMessage{fieldID: raw(row.Cells[0])}})
		}
		jobID := c.NewID()
		jobURL := base + "/data/csv-imports"
		t.Cleanup(func() {
			for _, table := range []string{"af_data_csv_imports", "af_data_csv_import_owners"} {
				if _, err := cfg.Engine.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", model.Definition.TenantID); err != nil {
					t.Error("clean help CSV exercise task")
				}
			}
		})
		input := c.CSVImportRequest{SchemaID: model.Definition.ID, ETag: model.ETag, Chunks: [][]c.TransactionOperation{operations}}
		var accepted c.CSVImportStatus
		browser.request("POST", jobURL, input, map[string]string{"Idempotency-Key": jobID}, 202, &accepted)
		browser.request("POST", jobURL, input, map[string]string{"Idempotency-Key": jobID}, 202, nil)
		workerCtx, cancel := context.WithCancel(ctx)
		workerDone := make(chan struct{})
		go func() { defer close(workerDone); data.RunCSVImportWorker(workerCtx, cfg) }()
		defer func() { cancel(); <-workerDone }()
		var completed c.CSVImportStatus
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
			browser.request("GET", jobURL+"/"+jobID, nil, nil, 200, &completed)
			if completed.Status == "succeeded" {
				break
			}
			if completed.Status != "queued" {
				t.Fatalf("help CSV worker failed: state=%s", completed.Status)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if completed.Status != "succeeded" || completed.Completed != 1 || completed.Total != 1 {
			t.Fatal("help CSV exercise did not complete through the real persistent worker")
		}
		var replay c.CSVImportStatus
		browser.request("POST", jobURL, input, map[string]string{"Idempotency-Key": jobID}, 202, &replay)
		if replay.ID != completed.ID || replay.Status != completed.Status || replay.Completed != completed.Completed {
			t.Fatal("help CSV original request replay did not keep the completed task")
		}
		var records c.QueryResult
		browser.request("POST", base+"/data/query", c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID}, Select: []string{fieldID}, Page: c.Page{Limit: 20}}, nil, 200, &records)
		counts := map[string]int{}
		for _, row := range records.Data {
			var title string
			if json.Unmarshal(row.Values[fieldID], &title) != nil {
				t.Fatal("help record lost title")
			}
			counts[title]++
		}
		if len(records.Data) != 3 || counts[firstTitle] != 1 || counts[csvRows[1][0]] != 1 || counts[csvRows[2][0]] != 1 {
			t.Fatal("help CSV source rows were missing or duplicated after replay")
		}
	})
}

func TestHelpPythonExample(t *testing.T) {
	if os.Getenv("EXECUTION_TEST_DOCKER") != "1" {
		t.Skip("set EXECUTION_TEST_DOCKER=1 to execute the help Python example in a real isolated container")
	}
	guide := helpGuide(t, "automation")
	source := helpExampleBlock(t, guide, "python")
	inputName := helpExampleMatch(t, guide, `必填字符串输入“([^”]+)”`)
	outputName := helpExampleMatch(t, guide, `字符串输出“([^”]+)”`)
	inputValue := helpExampleMatch(t, guide, `试运行输入两侧带空格的“([^”]+)”`)
	expected := helpExampleMatch(t, guide, `预期输出“([^”]+)”`)
	runner := &execution.DockerRunner{Isolation: "trusted", Image: os.Getenv("ONTOLOGY_PYTHON_IMAGE"), Binary: os.Getenv("ONTOLOGY_DOCKER_BINARY")}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	imageID, err := runner.Ready(ctx)
	if err != nil {
		t.Fatal("trusted local Python image is not ready")
	}
	result, err := runner.Run(ctx, &c.ScriptRuntime{Language: "python", Source: source, Entrypoint: "main", TimeoutSeconds: 10}, map[string]json.RawMessage{inputName: raw(inputValue)}, imageID)
	if err != nil {
		t.Fatal("help Python example failed in its isolated runtime")
	}
	if len(result) != 1 || string(result[outputName]) != string(raw(expected)) {
		t.Fatal("help Python source did not produce the documented trimmed title")
	}
}
