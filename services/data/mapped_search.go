package data

import (
	"context"
	"database/sql"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Reverse mappings may bind an existing native index, but never create or
// rebuild source indexes through a read-only model publication.
func verifyMappedFulltext(ctx context.Context, db schemaCatalog, d c.Definition, table *mappedTable) error {
	if err := checkFulltextBackend(ctx, db, d.Schema); err != nil {
		return err
	}
	var name, ddl string
	if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE "+table.qualified()).Scan(&name, &ddl); err != nil {
		return err
	}
	for _, index := range d.Schema.Indexes {
		if index.Type != "fulltext" {
			continue
		}
		_, columns, err := mappedIndexTable([]*mappedTable{table}, index)
		if err != nil {
			return err
		}
		found := false
		for _, actual := range table.catalog.Indexes {
			if d.Schema.Mode == "schema_2_db" && actual.Name != physical("ix_", index.ID) {
				continue
			}
			if actual.Type != "fulltext" || actual.LookupDisabled || len(actual.Columns) != 1 || len(columns) != 1 || actual.Columns[0] != columns[0] {
				continue
			}
			prefix := "FULLTEXT KEY " + table.quoted(actual.Name) + " (" + table.quoted(columns[0]) + ")"
			at := strings.Index(ddl, prefix)
			if at >= 0 && strings.Contains(strings.SplitN(ddl[at:], "\n", 2)[0], "WITH PARSER "+table.quoted("ngram")) {
				found = true
				break
			}
		}
		if !found {
			return problem(409, "search_index_changed", "来源缺少声明字段的可用ngram单字段全文索引，请由来源管理员核对")
		}
	}
	return nil
}

func verifyForwardFulltextIndex(ctx context.Context, db schemaCatalog, table *mappedTable, name, column string) error {
	var tableName, ddl string
	if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE "+table.qualified()).Scan(&tableName, &ddl); err != nil {
		return err
	}
	prefix := "FULLTEXT KEY " + table.quoted(name) + " (" + table.quoted(column) + ")"
	at := strings.Index(ddl, prefix)
	if at < 0 || !strings.Contains(strings.SplitN(ddl[at:], "\n", 2)[0], "WITH PARSER "+table.quoted("ngram")) {
		return problem(422, "source_drift", "已纳管全文索引的类型、字段或ngram解析器与当前定义不一致")
	}
	return nil
}

func openSearchConnection(ctx context.Context, db *sql.DB) (*sql.Conn, func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	restore, err := fulltextSession(ctx, conn)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, func() { restore(); conn.Close() }, nil
}
