package data

import (
	"context"
	"database/sql"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// sqliteMappingTable inspects only the schema of an existing table. Keep
// discovery, topology and column checks on a single SQLite read snapshot.
func sqliteMappingTable(ctx context.Context, db *sql.DB, source c.DataSource, table string) (c.SourceTable, error) {
	var empty c.SourceTable
	if _, err := sourceQuote("sqlite", table); err != nil || !mappedName(table) {
		return empty, problem(422, "invalid_mapping", "请指定有效的 SQLite 普通表名")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return empty, sqliteCatalogError()
	}
	defer tx.Rollback()
	return sqliteMappingSnapshot(ctx, tx, source, table)
}

func sqliteMappingSnapshot(ctx context.Context, tx *sql.Tx, source c.DataSource, table string) (c.SourceTable, error) {
	var empty c.SourceTable
	names, err := sqlitePreviewColumns(ctx, tx, table)
	if err != nil {
		return empty, err
	}
	// A true INTEGER PRIMARY KEY aliases rowid. An inline DESC primary
	// key, a composite key, and unique constraints create separate indexes.
	// SQLite does not expose column collations in table_xinfo. Conservatively
	// reject declarations containing COLLATE, even in comments or literals.
	var strict, withoutRowID, indexed, collated bool
	err = tx.QueryRowContext(ctx, `SELECT strict,wr,
		EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='index' AND tbl_name=?),
		(SELECT instr(upper(sql),'COLLATE')>0 FROM main.sqlite_schema WHERE type='table' AND name=?)
		FROM pragma_table_list() WHERE schema='main' AND name=? COLLATE BINARY`, table, table, table).
		Scan(&strict, &withoutRowID, &indexed, &collated)
	if err != nil {
		return empty, sqliteCatalogError()
	}
	if !strict || withoutRowID || indexed && source.SQLiteWritable || collated {
		return empty, problem(422, "unsupported_source_topology", "SQLite 映射要求无显式排序规则的 STRICT 普通行号表，可写来源不能有附加索引")
	}

	rows, err := tx.QueryContext(ctx, `SELECT name,type,"notnull",pk,dflt_value
		FROM pragma_table_xinfo(?, 'main') ORDER BY cid LIMIT 33`, table)
	if err != nil {
		return empty, sqliteCatalogError()
	}
	defer rows.Close()
	out := c.SourceTable{Namespace: "main", Name: table}
	var key string
	for rows.Next() {
		var col c.SourceColumn
		var required bool
		var pk int
		var defaultValue sql.NullString
		i := len(out.Columns)
		if rows.Scan(&col.Name, &col.DatabaseType, &required, &pk, &defaultValue) != nil ||
			i >= len(names) || names[i] != col.Name || !mappedName(col.Name) {
			return empty, sqliteCatalogError()
		}
		if _, err := sourceQuote("sqlite", col.Name); err != nil {
			return empty, err
		}
		col.Position = i + 1
		col.DatabaseType = strings.ToUpper(col.DatabaseType)
		switch col.DatabaseType {
		case "INTEGER", "INT":
			col.DataType = "int64"
		case "TEXT":
			col.DataType = "text"
		default:
			return empty, problem(422, "sqlite_unsupported_column", "SQLite 映射只支持 INTEGER、INT 和 TEXT 列")
		}
		if pk != 0 {
			if pk != 1 || key != "" || col.DatabaseType != "INTEGER" {
				return empty, problem(422, "invalid_source_key", "SQLite 映射需要单列 INTEGER PRIMARY KEY")
			}
			col.PrimaryKey = true
			key = col.Name
		}
		col.Nullable = !required && !col.PrimaryKey
		setSourceColumnDisplay(&col, defaultValue, sql.NullString{})
		out.Columns = append(out.Columns, col)
	}
	if rows.Err() != nil || len(out.Columns) != len(names) {
		return empty, sqliteCatalogError()
	}
	if key == "" {
		return empty, problem(422, "invalid_source_key", "SQLite 映射需要单列 INTEGER PRIMARY KEY")
	}
	out.Indexes = []c.SourceIndex{{Name: "PRIMARY", Primary: true, Unique: true, Columns: []string{key}}}
	if indexed {
		// Inspect the actual key columns, including expression and collation
		// metadata. Reject implicit, partial, unique and compound indexes.
		idx, err := tx.QueryContext(ctx, `SELECT i.name,i."unique",i.origin,i.partial,x.name,x."desc",x.coll
 FROM pragma_index_list(?, 'main') i LEFT JOIN pragma_index_xinfo(i.name,'main') x ON x."key"=1
 ORDER BY i.name,x.seqno LIMIT 33`, table)
		if err != nil {
			return empty, sqliteCatalogError()
		}
		defer idx.Close()
		seen := map[string]bool{}
		for idx.Next() {
			var name, origin, coll string
			var col sql.NullString
			var unique, partial, desc bool
			if err := idx.Scan(&name, &unique, &origin, &partial, &col, &desc, &coll); err != nil {
				return empty, sqliteCatalogError()
			}
			integer := false
			for _, c := range out.Columns {
				if c.Name == col.String && c.DataType == "int64" && !c.PrimaryKey {
					integer = true
				}
			}
			if seen[name] || len(seen) >= 32 || unique || partial || desc || origin != "c" || coll != "BINARY" || !integer || !mappedName(name) {
				return empty, problem(422, "unsupported_source_topology", "SQLite 只读映射仅支持普通非唯一单列整数升序索引")
			}
			seen[name] = true
			out.Indexes = append(out.Indexes, c.SourceIndex{Name: name, Columns: []string{col.String}})
		}
		if idx.Err() != nil || len(seen) == 0 {
			return empty, sqliteCatalogError()
		}
	}
	columns := append([]c.SourceColumn(nil), out.Columns...)
	for i := range columns {
		columns[i].DefaultValue = nil
	}
	out.Signature = digest(struct {
		Columns []c.SourceColumn
		Indexes []c.SourceIndex
		Version string
	}{columns, out.Indexes, sourceVersionSignature(source)})
	return out, nil
}
