package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type searchModel struct {
	current  c.CurrentDefinition
	decision c.Decision
	fields   []c.Property
	tables   []*mappedTable
}

func searchTokens(text string) ([]string, error) {
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) > 128 {
		return nil, problem(422, "invalid_search", "搜索内容最多128个字符")
	}
	terms := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	seen := map[string]bool{}
	unique := []string{}
	for _, term := range terms {
		if utf8.RuneCountInString(term) < 2 {
			return nil, problem(422, "invalid_search", "每个关键词至少两个字或字母")
		}
		if !seen[term] {
			unique = append(unique, term)
			seen[term] = true
		}
	}
	if len(unique) == 0 || len(unique) > 8 {
		return nil, problem(422, "invalid_search", "请输入一至八个关键词")
	}
	return unique, nil
}

func searchPhrase(terms []string) string {
	var phrases []string
	for _, term := range terms {
		phrases = append(phrases, "+"+strconv.Quote(term))
	}
	return strings.Join(phrases, " ")
}

func searchFragments(text string, terms []string) []c.SearchFragment {
	var out []c.SearchFragment
	for len(text) > 0 {
		first, length := -1, 0
		for _, term := range terms {
			at := strings.Index(text, term)
			if at >= 0 && (first < 0 || at < first || at == first && len(term) > length) {
				first, length = at, len(term)
			}
		}
		if first < 0 {
			out = append(out, c.SearchFragment{Text: text})
			break
		}
		if first > 0 {
			out = append(out, c.SearchFragment{Text: text[:first]})
		}
		out = append(out, c.SearchFragment{Text: text[first : first+length], Match: true})
		text = text[first+length:]
	}
	return out
}

func searchFields(d c.Definition, decision c.Decision) []c.Property {
	fields := []c.Property{}
	for _, index := range d.Schema.Indexes {
		if index.Type != "fulltext" {
			continue
		}
		id := index.FieldIDs[0]
		for _, field := range d.Schema.Properties {
			if field.ID == id && fieldAllowed(decision.ReadFields, id) {
				fields = append(fields, field)
			}
		}
	}
	sort.Slice(fields, func(i, j int) bool { return fields[i].ID < fields[j].ID })
	return fields
}

// Only managed tables use the platform dialect. Mapped full-text indexes
// always run on the MySQL source, including in a mixed PostgreSQL page.
func (model searchModel) compile(platformPostgres bool, tenant string, terms []string, lastID string, limit int) (string, []any, error) {
	if model.current.Definition.Schema.StorageBinding != nil {
		if len(model.tables) != 1 || model.tables[0].source.Driver != "mysql" {
			return "", nil, problem(422, "search_storage_unsupported", "外部全文检索仅支持MySQL单主表")
		}
	} else if platformPostgres {
		return compilePostgresSearch(model, tenant, terms, lastID, limit)
	}
	return compileSearch(model, tenant, searchPhrase(terms), terms[0], lastID, limit)
}

func compileSearch(model searchModel, tenant, phrase, term, lastID string, limit int) (string, []any, error) {
	table, key, comparison := quote(tableName(model.current.Definition.ID)), "id", "id"
	column := func(field c.Property) string { return quote(columnName(field.ID)) }
	compiler := expressionCompiler{schema: model.current.Definition.Schema, allowed: []string{"*"}}
	tenantPredicate, tenantArgs := "tenant_id=?", []any{tenant}
	var lastArgument any = lastID
	if len(model.tables) > 0 {
		primary := model.tables[0]
		table, key = primary.qualified(), primary.quoted(primary.keyColumn)
		comparison, _ = mappedKeySQL(primary)
		column = func(field c.Property) string { return primary.quoted(field.Mapping.Column) }
		compiler.column, compiler.parameter = mappedFilterColumn(model.tables), mappedParameter("mysql")
		tenantPredicate, tenantArgs = "1=1", nil
		if primary.tenantColumn != "" {
			tenantPredicate, tenantArgs = sourceExactStringColumn(primary, primary.tenantColumn)+"="+sourceExactStringParameter(primary), []any{tenant}
		}
		if lastID != "" {
			var err error
			lastArgument, err = mappedKeyArgument(primary, lastID)
			if err != nil {
				return "", nil, err
			}
		}
	}
	selected := []string{key}
	var args []any
	for _, field := range model.fields {
		col := column(field)
		match := "MATCH(" + col + ") AGAINST (? IN BOOLEAN MODE)"
		selected = append(selected, "CASE WHEN "+match+">0 THEN SUBSTRING("+col+",GREATEST(1,LOCATE(?,"+col+")-96),320) END")
		args = append(args, phrase, term)
	}
	filter, filterArgs, err := compiler.compile(model.decision.RowFilter, 0)
	if err != nil {
		return "", nil, err
	}
	statement := "SELECT " + strings.Join(selected, ",") + " FROM " + table + " WHERE " + tenantPredicate + " AND (" + filter + ") AND ("
	args = append(args, tenantArgs...)
	args = append(args, filterArgs...)
	matches := []string{}
	for _, field := range model.fields {
		matches = append(matches, "MATCH("+column(field)+") AGAINST (? IN BOOLEAN MODE)>0")
		args = append(args, phrase)
	}
	statement += strings.Join(matches, " OR ") + ")"
	if lastID != "" {
		statement += " AND " + comparison + ">?"
		args = append(args, lastArgument)
	}
	statement += " ORDER BY " + comparison + " LIMIT ?"
	args = append(args, limit)
	return statement, args, nil
}

func (h *handler) searchHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	postgres := h.platformPostgres()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if h.cfg.Engine == nil {
		writeError(w, problem(503, "storage_unavailable", "搜索存储未配置"))
		return
	}
	var input c.SearchRequest
	if err = decode(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	terms, err := searchTokens(input.Text)
	if err != nil {
		writeError(w, err)
		return
	}
	if len(input.SchemaIDs) == 0 || len(input.SchemaIDs) > 8 || input.Limit < 1 || input.Limit > 25 {
		writeError(w, problem(422, "search_budget", "选择一至八个模型，每页一至25条"))
		return
	}
	sort.Strings(input.SchemaIDs)
	models := []searchModel{}
	defer func() {
		for _, model := range models {
			closeMappedTables(model.tables)
		}
	}()
	var contexts []any
	for i, id := range input.SchemaIDs {
		if !uuidPattern.MatchString(id) || i > 0 && input.SchemaIDs[i-1] == id {
			writeError(w, problem(422, "invalid_search", "模型标识无效或重复"))
			return
		}
		current, e := h.current(ctx, p.TenantID, id)
		if e != nil {
			writeError(w, e)
			return
		}
		if current.Definition.Schema == nil {
			writeError(w, problem(422, "search_storage_unsupported", "当前定义不是可搜索模型"))
			return
		}
		if input.CategoryID != "" && current.Definition.CategoryID != input.CategoryID {
			writeError(w, problem(422, "search_category_mismatch", "所选模型不属于当前分类"))
			return
		}
		decision, e := h.authorize(ctx, p, "instance.query", id)
		if e != nil {
			writeError(w, e)
			return
		}
		if err = h.validateQuerySchema(current.Definition); err != nil {
			writeError(w, err)
			return
		}
		fields := searchFields(current.Definition, decision)
		if len(fields) == 0 {
			writeError(w, problem(403, "search_unavailable", "所选模型没有可搜索的已授权全文字段"))
			return
		}
		model := searchModel{current: current, decision: decision, fields: fields}
		var sourceContext any
		if current.Definition.Schema.StorageBinding != nil {
			model.tables, e = h.mappedTables(ctx, current.Definition, false)
			if e != nil {
				writeError(w, e)
				return
			}
			models = append(models, model)
			if e = validateCurrentMappedCatalog(ctx, current, model.tables); e != nil {
				writeError(w, e)
				return
			}
			sourceContext = []string{model.tables[0].source.ID, model.tables[0].source.ETag, model.tables[0].catalog.Signature}
		} else {
			models = append(models, model)
		}
		contexts = append(contexts, []any{id, current.ETag, decision, fields, sourceContext})
	}
	fingerprint := digest([]any{terms, input.SchemaIDs, input.CategoryID, input.Limit})
	contextDigest := digest(contexts)
	lastModel, lastID := "", ""
	if input.Cursor != "" {
		cursor, e := parseBoundCursor(h.cfg.CursorSecret, input.Cursor, false)
		if e != nil {
			writeError(w, e)
			return
		}
		if cursor.SchemaID != "search" || cursor.TenantID != p.TenantID || cursor.Subject != p.Subject || cursor.Fingerprint != fingerprint || cursor.Digest != contextDigest || json.Unmarshal(cursor.LastValue, &lastModel) != nil {
			writeError(w, problem(422, "invalid_cursor", "搜索条件、定义或权限已改变"))
			return
		}
		lastID = cursor.LastID
	}
	conn, err := h.cfg.Engine.DB().Conn(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	defer conn.Close()
	for _, model := range models {
		if !postgres && len(model.tables) == 0 {
			restore, e := fulltextSession(ctx, conn)
			if e != nil {
				writeError(w, e)
				return
			}
			defer restore()
			break
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		writeError(w, err)
		return
	}
	defer tx.Rollback()
	out := c.SearchResult{Data: []c.SearchHit{}}
	for _, model := range models {
		if err = h.gate(ctx, tx, p, model.current); err != nil {
			writeError(w, err)
			return
		}
		if len(model.tables) > 0 {
			// mappedTables already verified the source index and parser.
			continue
		}
		if postgres {
			err = verifyPostgresSearchTable(ctx, tx, model.current.Definition)
		} else if verifyFulltextTable(ctx, tx, model.current.Definition) != nil {
			err = problem(409, "search_index_changed", "全文索引状态已改变，请核对存储")
		}
		if err != nil {
			writeError(w, err)
			return
		}
	}
	// Verify the whole selection before emitting even a full first page.
	for _, model := range models {
		if model.current.Definition.ID < lastModel {
			continue
		}
		after := ""
		if model.current.Definition.ID == lastModel {
			after = lastID
		}
		remaining := input.Limit + 1 - len(out.Data)
		statement, args, e := model.compile(postgres, p.TenantID, terms, after, remaining)
		if e != nil {
			writeError(w, e)
			return
		}
		var rows *sql.Rows
		if len(model.tables) > 0 {
			source, close, failure := openSearchConnection(ctx, model.tables[0].db)
			if failure != nil {
				writeError(w, failure)
				return
			}
			defer close()
			rows, e = source.QueryContext(ctx, statement, args...)
		} else {
			rows, e = tx.QueryContext(ctx, statement, args...)
		}
		if e != nil {
			writeError(w, problem(422, "search_failed", "无法使用全文索引，请核对索引状态"))
			return
		}
		for rows.Next() {
			if len(out.Data) == input.Limit {
				out.HasMore = true
				break
			}
			hit := c.SearchHit{SchemaID: model.current.Definition.ID, SchemaName: model.current.Definition.Name, Fields: []c.SearchFieldHit{}}
			snippets := make([]sql.NullString, len(model.fields))
			dest := []any{&hit.ID}
			for i := range snippets {
				dest = append(dest, &snippets[i])
			}
			if e = rows.Scan(dest...); e != nil {
				rows.Close()
				writeError(w, e)
				return
			}
			for i, snippet := range snippets {
				if snippet.Valid {
					hit.Fields = append(hit.Fields, c.SearchFieldHit{FieldID: model.fields[i].ID, Name: model.fields[i].Name, Fragments: searchFragments(snippet.String, terms)})
				}
			}
			out.Data = append(out.Data, hit)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			writeError(w, e)
			return
		}
		if out.HasMore {
			break
		}
	}
	for _, model := range models {
		if len(model.tables) > 0 {
			table := model.tables[0]
			latest, _, e := h.loadSource(ctx, p.TenantID, table.source.ID)
			if e != nil {
				writeError(w, e)
				return
			}
			if latest.ETag != table.source.ETag || !latest.Enabled {
				writeError(w, problem(409, "source_changed", "搜索期间来源配置已改变"))
				return
			}
		}
		latest, e := h.current(ctx, p.TenantID, model.current.Definition.ID)
		if e != nil {
			writeError(w, e)
			return
		}
		if latest.ETag != model.current.ETag {
			writeError(w, problem(409, "definition_changed", "搜索模型已改变"))
			return
		}
		if err = h.recheck(ctx, p, "instance.query", model.current.Definition.ID, model.decision); err != nil {
			writeError(w, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		writeError(w, err)
		return
	}
	if out.HasMore {
		last := out.Data[len(out.Data)-1]
		model, _ := json.Marshal(last.SchemaID)
		out.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{SchemaID: "search", TenantID: p.TenantID, Subject: p.Subject, Digest: contextDigest, Fingerprint: fingerprint, LastID: last.ID, LastValue: model, Expires: time.Now().Add(15 * time.Minute).Unix()})
		if err != nil {
			writeError(w, err)
			return
		}
	}
	writeJSON(w, 200, out)
}

func isSearchable(d c.Definition, id string) bool {
	if d.Schema == nil {
		return false
	}
	for _, index := range d.Schema.Indexes {
		if index.Type == "fulltext" && len(index.FieldIDs) == 1 && index.FieldIDs[0] == id {
			return true
		}
	}
	return false
}
