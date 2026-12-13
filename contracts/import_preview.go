package contracts

const (
	MaxImportPreviewRows       = 4000
	MaxImportPreviewColumns    = 100
	MaxImportPreviewSheets     = 32
	MaxImportPreviewUnzipBytes = 32 << 20
)

// ImportPreview returns uncommitted file content for explicit field mapping.
// Values remain strings so numeric cells never pass through JSON float64.
type ImportPreview struct {
	SchemaID   string               `json:"schemaId"`
	SchemaETag string               `json:"schemaEtag"`
	SheetNames []string             `json:"sheetNames"`
	SheetName  string               `json:"sheetName"`
	Headers    []string             `json:"headers"`
	Rows       []ImportPreviewRow   `json:"rows"`
	Fields     []Property           `json:"fields"`
	Issues     []ImportPreviewIssue `json:"issues"`
}

type ImportPreviewRow struct {
	RowNumber int      `json:"rowNumber"`
	Cells     []string `json:"cells"`
}

// Column is one-based. Issues never include a formula or cell value.
type ImportPreviewIssue struct {
	RowNumber int    `json:"rowNumber"`
	Column    int    `json:"column"`
	Code      string `json:"code"`
	Message   string `json:"message"`
}
