package data

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type sqliteTable struct {
	Name string `json:"name"`
}

type sqlitePreviewResult struct {
	Columns []string    `json:"columns"`
	Rows    [][]*string `json:"rows"`
	HasMore bool        `json:"hasMore"`
}

// pragma_table_list distinguishes ordinary tables from virtual tables and
// their shadow tables. Match the exact name again inside the preview snapshot.
const sqliteOrdinaryTables = `SELECT name FROM pragma_table_list()
 WHERE schema='main' AND type='table'
 AND lower(name) NOT GLOB 'sqlite_*' AND lower(name) NOT GLOB 'af_*'`

func sqliteIdentifier(name string) bool {
	return name != "" && utf8.ValidString(name) && utf8.RuneCountInString(name) <= 128 && strings.IndexFunc(name, unicode.IsControl) < 0
}

func sqliteQuote(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func sqliteCatalogError() error {
	return problem(422, "source_catalog_failed", "无法读取 SQLite 表目录，请核对文件格式和目录权限")
}

func sqliteTables(ctx context.Context, db *sql.DB) ([]sqliteTable, error) {
	rows, err := db.QueryContext(ctx, sqliteOrdinaryTables+" ORDER BY name LIMIT 1001")
	if err != nil {
		return nil, sqliteCatalogError()
	}
	defer rows.Close()
	tables := []sqliteTable{}
	for rows.Next() {
		var table sqliteTable
		if len(tables) == 1000 {
			return nil, problem(422, "budget_exceeded", "单个 SQLite 数据源最多发现 1000 张普通表")
		}
		if rows.Scan(&table.Name) != nil || !sqliteIdentifier(table.Name) {
			return nil, sqliteCatalogError()
		}
		tables = append(tables, table)
	}
	if rows.Err() != nil {
		return nil, sqliteCatalogError()
	}
	return tables, nil
}

func sqlitePreviewColumns(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	var found string
	err := tx.QueryRowContext(ctx, sqliteOrdinaryTables+" AND name=? COLLATE BINARY", table).Scan(&found)
	if err == sql.ErrNoRows {
		return nil, problem(404, "source_table_not_found", "未找到可预览的 SQLite 普通表")
	}
	if err != nil || found != table {
		return nil, sqliteCatalogError()
	}
	rows, err := tx.QueryContext(ctx, "SELECT name,hidden FROM pragma_table_xinfo(?, 'main') ORDER BY cid LIMIT 33", table)
	if err != nil {
		return nil, sqliteCatalogError()
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name string
		var hidden int
		if rows.Scan(&name, &hidden) != nil || !sqliteIdentifier(name) {
			return nil, sqliteCatalogError()
		}
		if hidden != 0 {
			return nil, problem(422, "sqlite_unsupported_column", "暂不支持含生成列或隐藏列的 SQLite 表")
		}
		if len(columns) == 32 {
			return nil, problem(422, "budget_exceeded", "SQLite 表预览最多支持 32 列")
		}
		columns = append(columns, name)
	}
	if rows.Err() != nil || len(columns) == 0 {
		return nil, sqliteCatalogError()
	}
	return columns, nil
}

func sqlitePreview(ctx context.Context, db *sql.DB, table string) (sqlitePreviewResult, error) {
	var empty sqlitePreviewResult
	if !sqliteIdentifier(table) {
		return empty, problem(422, "invalid_source_table", "请指定有效的 SQLite 表名")
	}
	failed := problem(422, "source_query_failed", "无法读取 SQLite 表预览，请刷新目录后重试")
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return empty, failed
	}
	defer tx.Rollback()
	columns, err := sqlitePreviewColumns(ctx, tx, table)
	if err != nil {
		return empty, err
	}
	// CASE keeps blobs and large cells out of the Go driver. It also removes
	// declared-type hints so DATE/BOOLEAN values retain their SQLite storage class.
	fields := make([]string, len(columns))
	for i, name := range columns {
		col := "t." + sqliteQuote(name)
		fields[i] = "CASE WHEN typeof(" + col + ")='blob' THEN x'01' WHEN octet_length(" + col + ")>65536 THEN x'02' ELSE " + col + " END"
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+strings.Join(fields, ",")+" FROM main."+sqliteQuote(table)+" AS t LIMIT 51")
	if err != nil {
		return empty, failed
	}
	defer rows.Close()
	out := sqlitePreviewResult{Columns: columns, Rows: [][]*string{}}
	budget, err := newQueryBudget(columns)
	if err != nil {
		return empty, err
	}
	values, dest := make([]any, len(columns)), make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	for rows.Next() {
		if len(out.Rows) == 50 {
			out.HasMore = true
			break
		}
		if rows.Scan(dest...) != nil {
			return empty, failed
		}
		row := make([]*string, len(columns))
		for i, v := range values {
			row[i], err = sqlitePreviewCell(v)
			if err != nil {
				return empty, err
			}
		}
		if err := budget.add(row); err != nil {
			return empty, err
		}
		out.Rows = append(out.Rows, row)
	}
	if rows.Err() != nil {
		return empty, failed
	}
	return out, nil
}

func sqlitePreviewCell(value any) (*string, error) {
	invalid := func() error {
		return problem(422, "sqlite_unsupported_value", "SQLite 预览不支持二进制值、无效文本或非有限数值")
	}
	oversize := func() error {
		return problem(422, "budget_exceeded", "SQLite 预览单个值最多 64 KiB")
	}
	var s string
	switch v := value.(type) {
	case nil:
		return nil, nil
	case int64:
		s = strconv.FormatInt(v, 10)
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil, invalid()
		}
		s = strconv.FormatFloat(v, 'g', -1, 64)
	case string:
		// The database may use UTF-16. Recheck after conversion to UTF-8.
		if len(v) > 65536 {
			return nil, oversize()
		}
		if !utf8.ValidString(v) {
			return nil, invalid()
		}
		s = v
	case []byte:
		if len(v) == 1 && v[0] == 2 {
			return nil, oversize()
		}
		return nil, invalid()
	default:
		return nil, invalid()
	}
	return &s, nil
}
