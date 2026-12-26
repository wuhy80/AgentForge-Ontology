package data

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Only confirmed catalog drift invalidates an index. Transient lock conflicts
// and connection failures must not prompt a rebuild.
func verifyPostgresSearchTable(ctx context.Context, tx *sql.Tx, d c.Definition) error {
	spec, err := postgresManagedTable(d)
	if err != nil {
		return err
	}
	err = verifyPostgresManagedTable(ctx, tx, spec)
	var detail *apiError
	if errors.As(err, &detail) && detail.code == "physical_schema_changed" {
		return problem(409, "search_index_changed", "全文索引状态已改变，请核对存储")
	}
	switch postgresErrorCode(err) {
	case "55P03", "40P01":
		return problem(409, "transaction_conflict", "并发操作冲突，请核对后重试")
	}
	return err
}

// The GIN test may match pairs in the wrong order or in different parts of
// a document. Each visible field must independently contain every full term.
func compilePostgresSearch(model searchModel, tenant string, terms []string, lastID string, limit int) (string, []any, error) {
	if len(model.tables) != 0 || model.current.Definition.Schema.StorageBinding != nil {
		return "", nil, problem(422, "search_storage_unsupported", "PostgreSQL 平台全文检索仅支持托管模型")
	}
	compiler := expressionCompiler{schema: model.current.Definition.Schema, allowed: []string{"*"}, parameter: mappedParameter("postgresql")}
	filter, filterArgs, err := compiler.compile(model.decision.RowFilter, 0)
	if err != nil {
		return "", nil, err
	}
	// Never join pairs across a query separator. Deduplicate repeated pairs
	// before binding and keep the same collation as the managed expression.
	pairs := []any{}
	seen := map[string]bool{}
	for _, term := range terms {
		chars := []rune(term)
		for i := 1; i < len(chars); i++ {
			pair := string(chars[i-1 : i+1])
			if !seen[pair] {
				seen[pair] = true
				pairs = append(pairs, pair)
			}
		}
	}
	if len(pairs) == 0 || len(model.fields) == 0 {
		return "", nil, problem(422, "invalid_search", "没有可检索的关键词或字段")
	}
	array := "ARRAY[" + strings.TrimSuffix(strings.Repeat("?,", len(pairs)), ",") + "]::text[] COLLATE " + pgManagedIdent("C")
	selected := []string{"id"}
	var predicates []string
	var args, whereArgs []any
	for _, field := range model.fields {
		col := pgManagedIdent(columnName(field.ID)) + "::text"
		all := strings.Repeat("pg_catalog.strpos("+col+",?)>0 AND ", len(terms))
		all = strings.TrimSuffix(all, " AND ")
		selected = append(selected, "CASE WHEN "+all+" THEN pg_catalog.substr("+col+",GREATEST(1,pg_catalog.strpos("+col+",?)-96),320) END")
		predicates = append(predicates, "(public.af_data_bigrams("+col+") @> "+array+" AND "+all+")")
		whereArgs = append(whereArgs, pairs...)
		for _, term := range terms {
			args = append(args, term)
			whereArgs = append(whereArgs, term)
		}
		args = append(args, terms[0])
	}
	args = append(args, tenant)
	args = append(args, filterArgs...)
	args = append(args, whereArgs...)
	statement := "SELECT " + strings.Join(selected, ",") + " FROM public." + pgManagedIdent(tableName(model.current.Definition.ID)) + " WHERE tenant_id=? AND (" + filter + ") AND (" + strings.Join(predicates, " OR ") + ")"
	if lastID != "" {
		statement += " AND id>?"
		args = append(args, lastID)
	}
	statement += " ORDER BY id LIMIT ?"
	return managedSQL(statement, true), append(args, limit), nil
}
