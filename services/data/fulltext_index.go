package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func hasFulltext(schema *c.Schema) bool {
	for _, index := range schema.Indexes {
		if index.Type == "fulltext" {
			return true
		}
	}
	return false
}

func fulltextSession(ctx context.Context, conn *sql.Conn) (func(), error) {
	var size int
	var stopwords bool
	if err := conn.QueryRowContext(ctx, "SELECT @@ngram_token_size,@@SESSION.innodb_ft_enable_stopword").Scan(&size, &stopwords); err != nil {
		return nil, err
	}
	if size != 2 {
		return nil, problem(422, "unsupported_fulltext_parser", "全文索引要求二字分词配置")
	}
	if _, err := conn.ExecContext(ctx, "SET SESSION innodb_ft_enable_stopword=OFF"); err != nil {
		return nil, err
	}
	return func() {
		restore, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(restore, "SET SESSION innodb_ft_enable_stopword=?", stopwords); err != nil {
			// A session whose original parser settings could not be restored
			// must not be returned to the pool for another request.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}, nil
}

func (h *handler) createPlatformTable(ctx context.Context, d c.Definition, statement string) error {
	if !hasFulltext(d.Schema) {
		_, err := h.cfg.Engine.DB().ExecContext(ctx, statement)
		return err
	}
	conn, err := h.cfg.Engine.DB().Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	restore, err := fulltextSession(ctx, conn)
	if err != nil {
		return err
	}
	defer restore()
	_, err = conn.ExecContext(ctx, statement)
	return err
}

func verifyFulltextTable(ctx context.Context, db schemaCatalog, d c.Definition) error {
	if !hasFulltext(d.Schema) {
		return nil
	}
	var table, statement string
	if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE "+quote(tableName(d.ID))).Scan(&table, &statement); err != nil {
		return err
	}
	for _, index := range d.Schema.Indexes {
		if index.Type != "fulltext" {
			continue
		}
		var kind string
		name := physical("ix_", index.ID)
		if err := db.QueryRowContext(ctx, "SELECT index_type FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=? AND index_name=? LIMIT 1", tableName(d.ID), name).Scan(&kind); err != nil {
			return err
		}
		expected := "FULLTEXT KEY " + quote(name) + " (" + quote(columnName(index.FieldIDs[0])) + ")"
		start := strings.Index(statement, expected)
		if kind != "FULLTEXT" || start < 0 {
			return fmt.Errorf("fulltext index differs")
		}
		fragment := strings.SplitN(statement[start:], "\n", 2)[0]
		if !strings.Contains(fragment, "WITH PARSER "+quote("ngram")) {
			return fmt.Errorf("fulltext parser differs")
		}
	}
	return nil
}

func checkFulltextBackend(ctx context.Context, db schemaCatalog, schema *c.Schema) error {
	if !hasFulltext(schema) {
		return nil
	}
	var size int
	if err := db.QueryRowContext(ctx, "SELECT @@ngram_token_size").Scan(&size); err != nil {
		return err
	}
	if size != 2 {
		return problem(422, "unsupported_fulltext_parser", "全文索引要求二字分词配置")
	}
	return nil
}
