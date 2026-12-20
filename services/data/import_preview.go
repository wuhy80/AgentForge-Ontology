package data

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/xuri/excelize/v2"
)

const (
	maxImportArchiveEntries = 2048
	maxImportPreviewIssues  = 4000
)

func (h *handler) registerImportPreview(mux *http.ServeMux) {
	mux.HandleFunc("POST /data/schemas/{schemaId}/import-preview", h.importPreviewHTTP)
}

func (h *handler) importPreviewHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	query, err := importPreviewOptions(r)
	if err != nil {
		writeError(w, err)
		return
	}
	decision, err := h.authorize(r.Context(), p, "instance.create", r.PathValue("schemaId"))
	if err != nil {
		writeError(w, err)
		return
	}
	current, err := h.current(r.Context(), p.TenantID, r.PathValue("schemaId"))
	if err == nil {
		err = validateSchema(current.Definition)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if current.Definition.Schema.Abstract {
		writeError(w, problem(422, "abstract_schema", "抽象模型不能导入实例"))
		return
	}
	if len(r.Header.Values("If-Match")) != 1 {
		writeError(w, problem(428, "precondition_required", "文件预览需要当前模型的强 If-Match"))
		return
	}
	expected, err := mutationETag(r.Header.Get("If-Match"))
	if err != nil {
		writeError(w, err)
		return
	}
	if expected != current.ETag {
		writeError(w, problem(412, "precondition_failed", "模型已改变，请重新读取后预览文件"))
		return
	}
	fields := []c.Property{}
	for _, field := range current.Definition.Schema.Properties {
		if !field.Deprecated && !field.ReadOnly && field.Calculation == nil && field.FileKind == "" &&
			fieldAllowed(decision.WriteFields, field.ID) && fieldAllowed(decision.ReadFields, field.ID) {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		writeError(w, problem(403, "forbidden_field", "当前没有可用于导入预览的可读写字段"))
		return
	}
	if value := r.Header.Get("Content-Encoding"); value != "" && value != "identity" {
		writeError(w, problem(415, "import_encoding", "文件预览不接受 HTTP 内容压缩"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, c.MaxDataRequestBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			err = problem(413, "request_too_large", "导入文件不能超过8MiB")
		} else {
			err = problem(400, "import_file_unreadable", "无法读取完整导入文件，请重新选择文件")
		}
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), dataRequestTimeout)
	defer cancel()
	var result c.ImportPreview
	if query.format == "csv" {
		result, err = previewCSV(ctx, data)
	} else {
		result, err = previewXLSX(ctx, data, query.sheet)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	result.SchemaID, result.SchemaETag, result.Fields = current.Definition.ID, current.ETag, safeQueryProperties(fields)
	for i, field := range fields {
		// Defaults are needed to distinguish omitted required values from a
		// missing required input. These fields were both readable and writable.
		result.Fields[i].Default = field.Default
	}
	if _, err = encodeBudgetedJSON(result); err == nil {
		err = h.recheck(ctx, p, "instance.create", current.Definition.ID, decision)
	}
	if err == nil {
		var latest c.CurrentDefinition
		latest, err = h.current(ctx, p.TenantID, current.Definition.ID)
		if err == nil && (latest.ETag != current.ETag || c.EnumContextDigest(latest.Definition) != c.EnumContextDigest(current.Definition)) {
			err = problem(409, "definition_changed", "模型或枚举已改变，请重新预览文件")
		}
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, result)
}

type importPreviewQuery struct{ format, sheet string }

func importPreviewOptions(r *http.Request) (importPreviewQuery, error) {
	var out importPreviewQuery
	values, err := importPreviewQueryValues(r.URL.RawQuery)
	if err != nil {
		return out, err
	}
	out.format, out.sheet = values["format"], values["sheet"]
	if out.format != "csv" && out.format != "xlsx" {
		return out, problem(422, "import_format", "请选择csv或xlsx文件格式，旧版xls不受支持")
	}
	if out.format == "csv" && out.sheet != "" || len(out.sheet) > 255 || !utf8.ValidString(out.sheet) {
		return out, problem(422, "import_sheet", "工作表选择不合法")
	}
	return out, nil
}

func importPreviewQueryValues(raw string) (map[string]string, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, problem(422, "import_options", "文件预览参数不合法")
	}
	out := map[string]string{}
	for key, list := range values {
		if key != "format" && key != "sheet" || len(list) != 1 {
			return nil, problem(422, "import_options", "文件预览包含未知或重复参数")
		}
		out[key] = list[0]
	}
	return out, nil
}

func newImportPreview() c.ImportPreview {
	return c.ImportPreview{SheetNames: []string{}, Headers: []string{}, Rows: []c.ImportPreviewRow{}, Fields: []c.Property{}, Issues: []c.ImportPreviewIssue{}}
}

func previewCSV(ctx context.Context, data []byte) (c.ImportPreview, error) {
	out := newImportPreview()
	budget, _ := newQueryBudget(nil)
	if !utf8.Valid(data) {
		return out, problem(422, "import_encoding", "CSV文件必须使用UTF-8编码")
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = -1
	line := 1
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		before := reader.InputOffset()
		record, err := reader.Read()
		if err != nil && err != io.EOF {
			var parse *csv.ParseError
			if errors.As(err, &parse) {
				return out, problem(422, "import_csv_invalid", fmt.Sprintf("CSV第%d行附近的引号或分隔格式不合法", parse.Line))
			}
			return out, problem(422, "import_csv_invalid", "CSV文件格式不合法")
		}
		end := reader.InputOffset()
		nextLine := line + bytes.Count(data[before:end], []byte{'\n'})
		startLine := line
		if err == nil {
			startLine, _ = reader.FieldPos(0)
		} else {
			startLine += bytes.Count(data[before:end], []byte{'\n'})
		}
		// encoding/csv skips empty physical lines. Restore them as explicit rows
		// without confusing embedded newlines inside a quoted record.
		for line < startLine {
			if len(out.Headers) == 0 {
				return out, problem(422, "import_header", "第一行必须是CSV表头")
			}
			if e := appendImportRow(&out, line, make([]string, len(out.Headers)), true, budget); e != nil {
				return out, e
			}
			line++
		}
		if err == io.EOF {
			break
		}
		if len(record) > c.MaxImportPreviewColumns {
			return out, problem(422, "import_column_budget", "文件最多支持100列")
		}
		if len(out.Headers) == 0 {
			out.Headers = record
			if err := budget.add(record); err != nil {
				return out, err
			}
		} else if err := appendImportRow(&out, startLine, record, true, budget); err != nil {
			return out, err
		}
		line = nextLine
	}
	if len(out.Headers) == 0 || len(out.Rows) == 0 {
		return out, problem(422, "import_empty", "文件需要表头和至少一行数据")
	}
	return out, nil
}

func appendImportRow(out *c.ImportPreview, number int, cells []string, strictColumns bool, budget *jsonBudget) error {
	if len(out.Rows) >= c.MaxImportPreviewRows {
		return problem(422, "import_row_budget", "每次预览最多支持4000行数据")
	}
	if len(cells) > c.MaxImportPreviewColumns {
		return problem(422, "import_column_budget", "文件最多支持100列")
	}
	if strictColumns && len(cells) != len(out.Headers) {
		out.Issues = append(out.Issues, c.ImportPreviewIssue{RowNumber: number, Column: min(len(cells), len(out.Headers)) + 1, Code: "column_count", Message: "此行列数与表头不一致，请修正文件后重新预览"})
	}
	row := c.ImportPreviewRow{RowNumber: number, Cells: cells}
	if err := budget.add(row); err != nil {
		return err
	}
	out.Rows = append(out.Rows, row)
	return nil
}

type importWorkbookPackage struct {
	files map[string][]byte
}

// No package member is extracted. Verify actual decompressed bytes and CRCs,
// not only declared sizes, before handing the bounded archive to Excelize.
func inspectImportWorkbook(ctx context.Context, data []byte) (importWorkbookPackage, error) {
	out := importWorkbookPackage{files: map[string][]byte{}}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) == 0 {
		return out, problem(422, "import_xlsx_invalid", "文件不是可读取的xlsx工作簿；不支持加密文件或旧版xls")
	}
	if len(archive.File) > maxImportArchiveEntries {
		return out, problem(422, "import_workbook_budget", "工作簿内部文件数量超过预算")
	}
	remaining := int64(c.MaxImportPreviewUnzipBytes)
	for _, file := range archive.File {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		name := file.Name
		if name == "" || name == "." || name == ".." || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") || path.Clean(name) != strings.TrimSuffix(name, "/") || strings.HasPrefix(name, "../") || file.Mode()&os.ModeSymlink != 0 {
			return out, problem(422, "import_xlsx_invalid", "工作簿包含不合法的内部路径")
		}
		if _, duplicate := out.files[name]; duplicate {
			return out, problem(422, "import_xlsx_invalid", "工作簿包含重复的内部文件")
		}
		lower := strings.ToLower(name)
		if strings.Contains(lower, "vbaproject") || strings.HasPrefix(lower, "xl/externallinks/") || strings.HasPrefix(lower, "xl/activex/") || strings.HasPrefix(lower, "xl/embeddings/") {
			return out, problem(422, "import_workbook_feature", "导入预览不支持宏、外部工作簿引用或嵌入对象")
		}
		if file.UncompressedSize64 > uint64(remaining) {
			return out, problem(422, "import_workbook_budget", "工作簿解压内容不能超过32MiB")
		}
		member, err := file.Open()
		if err != nil {
			return out, problem(422, "import_xlsx_invalid", "无法读取工作簿内部文件")
		}
		raw, err := io.ReadAll(io.LimitReader(member, remaining+1))
		closeErr := member.Close()
		if int64(len(raw)) > remaining {
			return out, problem(422, "import_workbook_budget", "工作簿解压内容不能超过32MiB")
		}
		if err != nil || closeErr != nil {
			return out, problem(422, "import_xlsx_invalid", "工作簿内部数据校验失败")
		}
		remaining -= int64(len(raw))
		out.files[name] = raw
	}
	return out, nil
}

type importWorkbookSheet struct {
	Name string `xml:"name,attr"`
	ID   string `xml:"id,attr"`
}

func (p importWorkbookPackage) sheets() ([]string, map[string]string, error) {
	var book struct {
		Sheets []importWorkbookSheet `xml:"sheets>sheet"`
	}
	var links struct {
		Items []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
			Type   string `xml:"Type,attr"`
			Mode   string `xml:"TargetMode,attr"`
		} `xml:"Relationship"`
	}
	if xml.Unmarshal(p.files["xl/workbook.xml"], &book) != nil || xml.Unmarshal(p.files["xl/_rels/workbook.xml.rels"], &links) != nil || len(book.Sheets) == 0 {
		return nil, nil, problem(422, "import_xlsx_invalid", "工作簿缺少有效的工作表目录")
	}
	if len(book.Sheets) > c.MaxImportPreviewSheets {
		return nil, nil, problem(422, "import_sheet_budget", "工作簿最多支持32张工作表")
	}
	paths := map[string]string{}
	for _, link := range links.Items {
		if link.Mode == "External" || !strings.HasSuffix(link.Type, "/worksheet") {
			continue
		}
		target := path.Clean(path.Join("xl", link.Target))
		if strings.HasPrefix(link.Target, "/") {
			target = strings.TrimPrefix(path.Clean(link.Target), "/")
		}
		if !strings.HasPrefix(target, "xl/worksheets/") || paths[link.ID] != "" || p.files[target] == nil {
			return nil, nil, problem(422, "import_xlsx_invalid", "工作表关联路径不合法")
		}
		paths[link.ID] = target
	}
	names, sheets := []string{}, map[string]string{}
	for _, sheet := range book.Sheets {
		if sheet.Name == "" || sheets[sheet.Name] != "" || paths[sheet.ID] == "" {
			return nil, nil, problem(422, "import_xlsx_invalid", "仅支持具有唯一名称的普通工作表")
		}
		// Excelize resolves Rows by EqualFold. Preflight and reading must
		// refer to the same worksheet even when an exact name was supplied.
		for _, name := range names {
			if strings.EqualFold(name, sheet.Name) {
				return nil, nil, problem(422, "import_xlsx_invalid", "工作表名称存在歧义，请修正工作簿")
			}
		}
		names, sheets[sheet.Name] = append(names, sheet.Name), paths[sheet.ID]
	}
	return names, sheets, nil
}

type importSheetCell struct {
	Address string    `xml:"r,attr"`
	Type    string    `xml:"t,attr"`
	Value   string    `xml:"v"`
	Formula *struct{} `xml:"f"`
	Inline  struct {
		Raw string `xml:",innerxml"`
	} `xml:"is"`
}

// Preflight rejects sparse dimensions before Rows can expand them, validates
// typed shared-string references, and records formulas without exposing caches.
func inspectImportSheet(ctx context.Context, raw []byte, sharedLengths []int) (map[string]string, []c.ImportPreviewIssue, error) {
	types := map[string]string{}
	issues := []c.ImportPreviewIssue{}
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	previousRow, rowNumber, previousColumn := 0, 0, 0
	valueBudget := c.MaxDataResponseBytes - (16 << 10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, problem(422, "import_xlsx_invalid", "工作表XML格式不合法")
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "row":
			value := ""
			for _, attr := range start.Attr {
				if attr.Name.Local == "r" {
					value = attr.Value
				}
			}
			rowNumber, err = strconv.Atoi(value)
			if err != nil || rowNumber <= previousRow || rowNumber > c.MaxImportPreviewRows+1 {
				return nil, nil, problem(422, "import_row_budget", "工作表行号须递增且最多为4001（含表头）")
			}
			previousRow, previousColumn = rowNumber, 0
		case "c":
			var cell importSheetCell
			if decoder.DecodeElement(&cell, &start) != nil {
				return nil, nil, problem(422, "import_xlsx_invalid", "单元格XML格式不合法")
			}
			column, row, err := excelize.CellNameToCoordinates(cell.Address)
			if err != nil || row != rowNumber || column <= previousColumn || column > c.MaxImportPreviewColumns {
				return nil, nil, problem(422, "import_column_budget", "工作表单元格位置不合法或超过100列")
			}
			previousColumn = column
			cellSize := len(cell.Value)
			if cell.Formula != nil {
				types[cell.Address] = "formula"
				issues = append(issues, c.ImportPreviewIssue{RowNumber: row, Column: column, Code: "formula", Message: "公式单元格不能用于导入，请复制为值后重新预览"})
			}
			switch cell.Type {
			case "s":
				index, err := strconv.Atoi(cell.Value)
				if err != nil || index < 0 || index >= len(sharedLengths) {
					return nil, nil, problem(422, "import_xlsx_invalid", "工作簿共享文本引用不合法")
				}
				cellSize = sharedLengths[index]
			case "b":
				if cell.Value != "0" && cell.Value != "1" {
					return nil, nil, problem(422, "import_xlsx_invalid", "工作簿布尔单元格不合法")
				}
				if cell.Formula == nil {
					types[cell.Address] = "boolean"
				}
				cellSize = 5
			case "e":
				types[cell.Address] = "error"
				issues = append(issues, c.ImportPreviewIssue{RowNumber: row, Column: column, Code: "cell_error", Message: "单元格包含错误值，请修正后重新预览"})
			case "inlineStr":
				cellSize = len(cell.Inline.Raw)
			case "", "n", "d", "str":
			default:
				return nil, nil, problem(422, "import_xlsx_invalid", "工作簿包含不支持的单元格类型")
			}
			if cell.Formula != nil || cell.Type == "e" {
				cellSize = 0
			}
			valueBudget -= cellSize
			if valueBudget < 0 {
				return nil, nil, responseBudgetError()
			}
		case "mergeCell":
			for _, attr := range start.Attr {
				if attr.Name.Local == "ref" {
					column, row, err := excelize.CellNameToCoordinates(strings.Split(attr.Value, ":")[0])
					if err == nil {
						issues = append(issues, c.ImportPreviewIssue{RowNumber: row, Column: column, Code: "merged_cell", Message: "合并单元格不能确定逐行值，请取消合并后重新预览"})
					}
				}
			}
		}
		if len(issues) > maxImportPreviewIssues {
			return nil, nil, problem(422, "import_issue_budget", "工作表错误超过4000处，请先修正文件后重试")
		}
	}
	return types, issues, nil
}

func importSharedLengths(raw []byte) ([]int, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	var lengths []int
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return lengths, nil
		}
		if err != nil {
			return nil, problem(422, "import_xlsx_invalid", "工作簿共享文本格式不合法")
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "si" {
			var item struct {
				Raw string `xml:",innerxml"`
			}
			if decoder.DecodeElement(&item, &start) != nil {
				return nil, problem(422, "import_xlsx_invalid", "工作簿共享文本格式不合法")
			}
			lengths = append(lengths, len(item.Raw))
		}
	}
}

func previewXLSX(ctx context.Context, data []byte, selected string) (c.ImportPreview, error) {
	out := newImportPreview()
	budget, _ := newQueryBudget(nil)
	pkg, err := inspectImportWorkbook(ctx, data)
	if err != nil {
		return out, err
	}
	names, paths, err := pkg.sheets()
	if err != nil {
		return out, err
	}
	if selected == "" {
		selected = names[0]
	}
	if paths[selected] == "" {
		return out, problem(422, "import_sheet", "所选工作表不存在，请重新选择")
	}
	lengths, err := importSharedLengths(pkg.files["xl/sharedStrings.xml"])
	if err != nil {
		return out, err
	}
	types, issues, err := inspectImportSheet(ctx, pkg.files[paths[selected]], lengths)
	if err != nil {
		return out, err
	}
	book, err := excelize.OpenReader(bytes.NewReader(data), excelize.Options{RawCellValue: true, UnzipSizeLimit: c.MaxImportPreviewUnzipBytes, UnzipXMLSizeLimit: c.MaxImportPreviewUnzipBytes})
	if err != nil {
		return out, problem(422, "import_xlsx_invalid", "工作簿不可读取；不支持加密文件或旧版xls")
	}
	defer book.Close()
	rows, err := book.Rows(selected)
	if err != nil {
		return out, problem(422, "import_xlsx_invalid", "无法读取所选工作表")
	}
	defer rows.Close()
	out.SheetNames, out.SheetName, out.Issues = names, selected, issues
	rowNumber, width := 0, 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		rowNumber++
		cells, err := rows.Columns(excelize.Options{RawCellValue: true})
		if err != nil || len(cells) > c.MaxImportPreviewColumns {
			return out, problem(422, "import_xlsx_invalid", "无法读取工作表单元格或列数超过100")
		}
		for i := range cells {
			cell, _ := excelize.CoordinatesToCellName(i+1, rowNumber)
			switch types[cell] {
			case "formula", "error":
				cells[i] = ""
			case "boolean":
				cells[i] = strconv.FormatBool(cells[i] == "1")
			}
		}
		width = max(width, len(cells))
		if rowNumber == 1 {
			out.Headers = cells
			if err := budget.add(cells); err != nil {
				return out, err
			}
		} else if err := appendImportRow(&out, rowNumber, cells, false, budget); err != nil {
			return out, err
		}
	}
	if rows.Error() != nil {
		return out, problem(422, "import_xlsx_invalid", "工作表读取未完成")
	}
	if len(out.Headers) == 0 || len(out.Rows) == 0 {
		return out, problem(422, "import_empty", "所选工作表需要第一行表头和至少一行数据")
	}
	for len(out.Headers) < width {
		out.Headers = append(out.Headers, "")
	}
	for i := range out.Rows {
		for len(out.Rows[i].Cells) < width {
			out.Rows[i].Cells = append(out.Rows[i].Cells, "")
		}
	}
	return out, nil
}
