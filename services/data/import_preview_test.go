package data

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/xuri/excelize/v2"
)

func importWorkbookBytes(t *testing.T, configure func(*excelize.File)) []byte {
	t.Helper()
	book := excelize.NewFile()
	t.Cleanup(func() { _ = book.Close() })
	configure(book)
	buf, err := book.WriteToBuffer()
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func rewriteImportWorkbook(t *testing.T, source []byte, replacements map[string][]byte) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(source), int64(len(source)))
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	seen := map[string]bool{}
	for _, file := range reader.File {
		out, err := writer.Create(file.Name)
		if err != nil {
			t.Fatal(err)
		}
		if replacement, ok := replacements[file.Name]; ok {
			_, err = out.Write(replacement)
			seen[file.Name] = true
		} else {
			in, openErr := file.Open()
			if openErr != nil {
				t.Fatal(openErr)
			}
			_, err = io.Copy(out, in)
			_ = in.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, raw := range replacements {
		if seen[name] {
			continue
		}
		out, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := out.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func assertImportProblem(t *testing.T, err error, code string) {
	t.Helper()
	problem, ok := err.(*apiError)
	if !ok || problem.code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestImportPreviewCSVPreservesPositionsAndBlankRows(t *testing.T) {
	data := []byte("\ufeff名称,说明\r\n\"a,b\",\"第一行\r\n第二行\"\r\n\r\nx,y\r\n")
	preview, err := previewCSV(t.Context(), data)
	if err != nil {
		t.Fatal(err)
	}
	want := []c.ImportPreviewRow{{RowNumber: 2, Cells: []string{"a,b", "第一行\n第二行"}}, {RowNumber: 4, Cells: []string{"", ""}}, {RowNumber: 5, Cells: []string{"x", "y"}}}
	if !reflect.DeepEqual(preview.Rows, want) || len(preview.Issues) != 0 {
		t.Fatalf("CSV positions or values changed: %+v", preview)
	}
	uneven, err := previewCSV(t.Context(), []byte("a,b\nx\ny,z,extra\n"))
	if err != nil || len(uneven.Issues) != 2 || uneven.Issues[0].RowNumber != 2 || uneven.Issues[0].Column != 2 || uneven.Issues[1].Column != 3 {
		t.Fatalf("uneven columns not localized: %+v %v", uneven, err)
	}
}

func TestImportPreviewCSVRejectsMalformedAndOversizedContent(t *testing.T) {
	for name, item := range map[string]struct {
		raw  []byte
		code string
	}{
		"encoding": {[]byte{'h', '\n', 0xff}, "import_encoding"},
		"quotes":   {[]byte("header\n\"unclosed"), "import_csv_invalid"},
		"header":   {[]byte("\nheader\nvalue"), "import_header"},
		"empty":    {[]byte("header"), "import_empty"},
		"columns":  {[]byte(strings.Repeat("h,", 100) + "h\nvalue"), "import_column_budget"},
		"rows":     {[]byte("h\n" + strings.Repeat("v\n", c.MaxImportPreviewRows+1)), "import_row_budget"},
		"response": {[]byte("h\n" + strings.Repeat("<", 2<<20)), "response_budget"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := previewCSV(t.Context(), item.raw)
			assertImportProblem(t, err, item.code)
		})
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := previewCSV(canceled, []byte("h\nv")); err != context.Canceled {
		t.Fatal("canceled CSV parsed", err)
	}
}

func TestImportPreviewXLSXPreservesRawNumbersAndSelectsSheet(t *testing.T) {
	data := importWorkbookBytes(t, func(book *excelize.File) {
		_ = book.SetSheetRow("Sheet1", "A1", &[]string{"名称", "金额", "启用", "日期原值"})
		_ = book.SetCellStr("Sheet1", "A2", "样例")
		_ = book.SetCellDefault("Sheet1", "B2", "9007199254740993.001")
		_ = book.SetCellBool("Sheet1", "C2", true)
		_ = book.SetCellDefault("Sheet1", "D2", "45292.5")
		_ = book.SetCellStr("Sheet1", "A4", "隔行记录")
		_, _ = book.NewSheet("另一张")
		_ = book.SetSheetRow("另一张", "A1", &[]string{"项目"})
		_ = book.SetCellStr("另一张", "A2", "选中工作表")
	})
	preview, err := previewXLSX(t.Context(), data, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Rows) != 3 || preview.Rows[1].RowNumber != 3 || len(preview.Rows[1].Cells) != 4 ||
		preview.Rows[0].Cells[1] != "9007199254740993.001" || preview.Rows[0].Cells[2] != "true" || preview.Rows[0].Cells[3] != "45292.5" {
		t.Fatalf("XLSX values or blank row changed: %+v", preview)
	}
	other, err := previewXLSX(t.Context(), data, "另一张")
	if err != nil || other.SheetName != "另一张" || len(other.SheetNames) != 2 || other.Rows[0].Cells[0] != "选中工作表" {
		t.Fatalf("sheet selection failed: %+v %v", other, err)
	}
	_, err = previewXLSX(t.Context(), data, "不存在")
	assertImportProblem(t, err, "import_sheet")
}

func TestImportPreviewXLSXRejectsAmbiguousSheetNames(t *testing.T) {
	data := importWorkbookBytes(t, func(book *excelize.File) {
		if _, err := book.NewSheet("Other"); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Sheet1", "Other"} {
			_ = book.SetCellStr(name, "A1", "名称")
			_ = book.SetCellStr(name, "A2", name)
		}
	})
	pkg, err := inspectImportWorkbook(t.Context(), data)
	if err != nil {
		t.Fatal(err)
	}
	// Excelize won't create ambiguous names, so change only the directory.
	const directory = "xl/workbook.xml"
	for _, duplicate := range []string{"Sheet1", "sHEET1", "ſheet1"} {
		xml := bytes.Replace(pkg.files[directory], []byte(`name="Other"`), []byte(`name="`+duplicate+`"`), 1)
		ambiguous := rewriteImportWorkbook(t, data, map[string][]byte{directory: xml})
		for _, selected := range []string{"", "Sheet1", duplicate} {
			_, err := previewXLSX(t.Context(), ambiguous, selected)
			assertImportProblem(t, err, "import_xlsx_invalid")
		}
	}
}

func TestImportPreviewXLSXExplicitSheetAfterFirstSheetFailure(t *testing.T) {
	const sheet = "数据 + A"
	data := importWorkbookBytes(t, func(book *excelize.File) {
		if _, err := book.NewSheet(sheet); err != nil {
			t.Fatal(err)
		}
	})
	// Omit rows 2 and 3 from the XML entirely, including their row tags.
	data = rewriteImportWorkbook(t, data, map[string][]byte{
		"xl/worksheets/sheet2.xml": []byte(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>
			<row r="1"><c r="A1" t="inlineStr"><is><t>编码</t></is></c><c r="B1" t="inlineStr"><is><t>金额</t></is></c></row>
			<row r="4"><c r="B4"><v>9007199254740993.001</v></c></row>
		</sheetData></worksheet>`),
	})
	broken := rewriteImportWorkbook(t, data, map[string][]byte{"xl/worksheets/sheet1.xml": []byte(`<worksheet><sheetData>`)})
	for _, tc := range []struct {
		name string
		file []byte
		code string
	}{
		{"empty", data, "import_empty"},
		{"malformed", broken, "import_xlsx_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newImportHTTPFixture(t)
			headers := map[string][]string{"If-Match": {strconv.Quote(f.current.ETag)}}
			const query = "?format=xlsx"
			for suffix, code := range map[string]string{"": tc.code, "&sheet=Sheet1": tc.code, "&sheet=" + url.QueryEscape("数据 + a"): "import_sheet"} {
				response := f.request(tc.file, query+suffix, headers)
				var failure c.Error
				if response.Code != 422 || json.Unmarshal(response.Body.Bytes(), &failure) != nil || failure.Code != code {
					t.Fatalf("sheet %q: want 422 %s, got %d %s", suffix, code, response.Code, response.Body)
				}
			}
			response := f.request(tc.file, query+"&sheet="+url.QueryEscape(sheet), headers)
			var got c.ImportPreview
			if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &got) != nil {
				t.Fatalf("explicit selection: %d %s", response.Code, response.Body)
			}
			want := []c.ImportPreviewRow{
				{RowNumber: 2, Cells: []string{"", ""}},
				{RowNumber: 3, Cells: []string{"", ""}},
				{RowNumber: 4, Cells: []string{"", "9007199254740993.001"}},
			}
			if got.SheetName != sheet || !reflect.DeepEqual(got.SheetNames, []string{"Sheet1", sheet}) ||
				!reflect.DeepEqual(got.Headers, []string{"编码", "金额"}) || !reflect.DeepEqual(got.Rows, want) || len(got.Issues) != 0 {
				t.Fatalf("selected sheet or sparse rows changed: %+v", got)
			}
		})
	}
}

func TestImportPreviewXLSXNeverReturnsFormulaOrErrorCaches(t *testing.T) {
	data := importWorkbookBytes(t, func(book *excelize.File) {
		_ = book.SetSheetRow("Sheet1", "A1", &[]string{"公式", "错误", "合并"})
		_ = book.SetCellFormula("Sheet1", "A2", "SUM(1,2)")
		_ = book.SetCellStr("Sheet1", "B2", "placeholder")
		_ = book.MergeCell("Sheet1", "C2", "C3")
	})
	archive, _ := inspectImportWorkbook(t.Context(), data)
	sheet := string(archive.files["xl/worksheets/sheet1.xml"])
	start := strings.Index(sheet, `<c r="B2"`)
	end := strings.Index(sheet[start:], `</c>`) + start + len(`</c>`)
	sheet = sheet[:start] + `<c r="B2" t="e"><v>#DIV/0!</v></c>` + sheet[end:]
	data = rewriteImportWorkbook(t, data, map[string][]byte{"xl/worksheets/sheet1.xml": []byte(sheet)})
	preview, err := previewXLSX(t.Context(), data, "Sheet1")
	if err != nil {
		t.Fatal(err)
	}
	issues := map[string]c.ImportPreviewIssue{}
	for _, issue := range preview.Issues {
		issues[issue.Code] = issue
	}
	if issues["formula"].RowNumber != 2 || issues["formula"].Column != 1 || issues["cell_error"].Column != 2 || issues["merged_cell"].Column != 3 {
		t.Fatalf("issues not localized: %+v", preview.Issues)
	}
	if preview.Rows[0].Cells[0] != "" || preview.Rows[0].Cells[1] != "" {
		t.Fatal("formula or error cache was exposed")
	}
	encoded, _ := json.Marshal(preview)
	if bytes.Contains(encoded, []byte("SUM(")) || bytes.Contains(encoded, []byte("#DIV")) {
		t.Fatal("formula content entered response")
	}
}

func TestImportPreviewXLSXBoundsArchivesAndSparseDimensions(t *testing.T) {
	base := importWorkbookBytes(t, func(book *excelize.File) {
		_ = book.SetCellStr("Sheet1", "A1", "列")
		_ = book.SetCellStr("Sheet1", "A2", "值")
	})
	for name, test := range map[string]struct {
		files map[string][]byte
		code  string
	}{
		"macro":       {map[string][]byte{"xl/vbaProject.bin": {0}}, "import_workbook_feature"},
		"external":    {map[string][]byte{"xl/externalLinks/externalLink1.xml": []byte("<externalLink/>")}, "import_workbook_feature"},
		"archive":     {map[string][]byte{"large.xml": bytes.Repeat([]byte{'a'}, c.MaxImportPreviewUnzipBytes)}, "import_workbook_budget"},
		"sparse-row":  {map[string][]byte{"xl/worksheets/sheet1.xml": []byte(`<worksheet><sheetData><row r="4002"><c r="A4002"><v>1</v></c></row></sheetData></worksheet>`)}, "import_row_budget"},
		"wide-column": {map[string][]byte{"xl/worksheets/sheet1.xml": []byte(`<worksheet><sheetData><row r="1"><c r="CW1"><v>1</v></c></row></sheetData></worksheet>`)}, "import_column_budget"},
		"bad-shared":  {map[string][]byte{"xl/worksheets/sheet1.xml": []byte(`<worksheet><sheetData><row r="1"><c r="A1" t="s"><v>-1</v></c></row></sheetData></worksheet>`)}, "import_xlsx_invalid"},
		"traversal":   {map[string][]byte{"../escape.xml": []byte("x")}, "import_xlsx_invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := previewXLSX(t.Context(), rewriteImportWorkbook(t, base, test.files), "")
			assertImportProblem(t, err, test.code)
		})
	}
	_, err := previewXLSX(t.Context(), []byte{0xd0, 0xcf, 0x11, 0xe0}, "")
	assertImportProblem(t, err, "import_xlsx_invalid")
	manySheets := importWorkbookBytes(t, func(book *excelize.File) {
		for n := 0; n < c.MaxImportPreviewSheets; n++ {
			_, _ = book.NewSheet("extra-" + strconv.Itoa(n))
		}
	})
	_, err = previewXLSX(t.Context(), manySheets, "")
	assertImportProblem(t, err, "import_sheet_budget")
}

func TestImportPreviewXLSXBudgetsRepeatedSharedTextBeforeExpansion(t *testing.T) {
	data := importWorkbookBytes(t, func(book *excelize.File) {
		_ = book.SetCellStr("Sheet1", "A1", "文本")
		for row := 2; row <= 101; row++ {
			_ = book.SetCellStr("Sheet1", "A"+strconv.Itoa(row), strings.Repeat("大", 32767))
		}
	})
	_, err := previewXLSX(t.Context(), data, "")
	assertImportProblem(t, err, "response_budget")
}

type importHTTPFixture struct {
	current c.CurrentDefinition
	grant   c.Decision
	app     http.Handler
	p       c.Principal
	onAuth  func(int)
	auths   int
}

func newImportHTTPFixture(t *testing.T) *importHTTPFixture {
	t.Helper()
	d := testDefinition()
	d.Schema.Properties[0].Default = raw("默认编码")
	f := &importHTTPFixture{current: c.CurrentDefinition{Definition: d, ETag: "preview-current", Status: "active"}, p: c.Principal{TenantID: d.TenantID, Subject: "importer"}, grant: c.Decision{Allow: true, ReadFields: []string{testFieldCode}, WriteFields: []string{"*"}, State: "current-grant"}}
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Tenant-ID") != f.current.Definition.TenantID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, f.current)
	}))
	t.Cleanup(metadata.Close)
	f.app = NewHandler(Config{MetadataURL: metadata.URL, ServiceToken: strings.Repeat("s", 32), Authorizer: authorizerFunc(func(_ context.Context, _ c.Principal, request c.AuthorizationRequest) (c.Decision, error) {
		if request.Operation != "instance.create" {
			t.Errorf("preview requested unexpected permission %q", request.Operation)
		}
		f.auths++
		if f.onAuth != nil {
			f.onAuth(f.auths)
		}
		return f.grant, nil
	})})
	return f
}

func (f *importHTTPFixture) request(body []byte, query string, headers map[string][]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/data/schemas/"+f.current.Definition.ID+"/import-preview"+query, bytes.NewReader(body))
	for name, values := range headers {
		for _, value := range values {
			r.Header.Add(name, value)
		}
	}
	r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
	w := httptest.NewRecorder()
	f.app.ServeHTTP(w, r)
	return w
}

func TestImportPreviewHTTPUsesCurrentCreateGrantAndStrongModelETag(t *testing.T) {
	f := newImportHTTPFixture(t)
	response := f.request([]byte("设备编码\nA"), "?format=csv", map[string][]string{"If-Match": {`"preview-current"`}})
	if response.Code != 200 {
		t.Fatalf("preview: %d %s", response.Code, response.Body)
	}
	var result c.ImportPreview
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Fields) != 1 || result.Fields[0].ID != testFieldCode || string(result.Fields[0].Default) != string(raw("默认编码")) || result.Fields[0].Mapping != nil ||
		result.SchemaETag != f.current.ETag || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("wrong safe metadata: %+v", result)
	}
	if bytes.Contains(response.Body.Bytes(), []byte("采购价")) {
		t.Fatal("hidden field was exposed")
	}
	for name, test := range map[string]struct {
		query   string
		headers map[string][]string
		status  int
	}{
		"missing":   {"?format=csv", nil, 428},
		"weak":      {"?format=csv", map[string][]string{"If-Match": {`W/"preview-current"`}}, 428},
		"stale":     {"?format=csv", map[string][]string{"If-Match": {`"old"`}}, 412},
		"duplicate": {"?format=csv", map[string][]string{"If-Match": {`"preview-current"`, `"preview-current"`}}, 428},
		"format":    {"?format=xls", map[string][]string{"If-Match": {`"preview-current"`}}, 422},
		"unknown":   {"?format=csv&secret=x", map[string][]string{"If-Match": {`"preview-current"`}}, 422},
		"sheet":     {"?format=csv&sheet=a", map[string][]string{"If-Match": {`"preview-current"`}}, 422},
		"multi":     {"?format=csv&format=xlsx", map[string][]string{"If-Match": {`"preview-current"`}}, 422},
		"gzip":      {"?format=csv", map[string][]string{"If-Match": {`"preview-current"`}, "Content-Encoding": {"gzip"}}, 415},
	} {
		t.Run(name, func(t *testing.T) {
			response := f.request([]byte("h\nv"), test.query, test.headers)
			if response.Code != test.status {
				t.Fatalf("want %d got %d: %s", test.status, response.Code, response.Body)
			}
		})
	}
}

func TestImportPreviewHTTPRejectsOversizeAndRechecksAuthorization(t *testing.T) {
	f := newImportHTTPFixture(t)
	headers := map[string][]string{"If-Match": {`"preview-current"`}}
	if response := f.request(bytes.Repeat([]byte{'x'}, c.MaxDataRequestBytes+1), "?format=csv", headers); response.Code != 413 {
		t.Fatalf("oversize: %d %s", response.Code, response.Body)
	}
	f.auths = 0
	f.onAuth = func(n int) {
		if n == 2 {
			f.grant.Allow = false
		}
	}
	response := f.request([]byte("h\nnot-for-revoked-user"), "?format=csv", headers)
	if response.Code != 403 || bytes.Contains(response.Body.Bytes(), []byte("not-for-revoked-user")) {
		t.Fatalf("revoked preview leaked content: %d %s", response.Code, response.Body)
	}
	f.grant.Allow, f.auths = true, 0
	f.onAuth = func(n int) {
		if n == 2 {
			f.current.ETag = "changed"
		}
	}
	response = f.request([]byte("h\nnot-after-change"), "?format=csv", headers)
	if response.Code != 409 || bytes.Contains(response.Body.Bytes(), []byte("not-after-change")) {
		t.Fatalf("changed preview leaked content: %d %s", response.Code, response.Body)
	}
}

func TestImportPreviewOptionsRejectMalformedQuery(t *testing.T) {
	request := httptest.NewRequest("POST", "/?format=csv&bad=%Q", nil)
	_, err := importPreviewOptions(request)
	assertImportProblem(t, err, "import_options")
	// Keep direct helpers' error strings free of input cell contents.
	_, err = previewCSV(t.Context(), []byte("h\n\"secret-value"))
	if err == nil || strings.Contains(fmt.Sprint(err), "secret-value") {
		t.Fatal("parser error included input content", err)
	}
}
