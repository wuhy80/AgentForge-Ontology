package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const (
	semanticMaxRows      = 1000
	semanticMaxChunks    = 1024
	semanticMaxTextBytes = 2 << 20
	semanticChunkSize    = 400
	semanticOverlap      = 80
)

type semanticChunk struct {
	hit         c.SemanticHit
	contentHash string
	vector      []float64
}

type semanticScope struct {
	current  c.CurrentDefinition
	decision c.Decision
	fields   []c.Property
}

func (h *handler) registerSemanticSearch(mux *http.ServeMux) {
	mux.HandleFunc("POST /data/semantic-search", h.semanticSearchHTTP)
	mux.HandleFunc("POST /data/knowledge/ask", h.knowledgeAskHTTP)
	mux.HandleFunc("POST /data/schemas/{schemaId}/semantic-index/rebuild", h.semanticRebuildHTTP)
}

func splitSemanticText(text string) []string {
	runes := []rune(strings.TrimSpace(text))
	var out []string
	for start := 0; start < len(runes); start += semanticChunkSize - semanticOverlap {
		end := start + semanticChunkSize
		if end > len(runes) {
			end = len(runes)
		}
		out = append(out, string(runes[start:end]))
		if end == len(runes) {
			break
		}
	}
	return out
}

func validateSemanticRequest(input *c.SemanticSearchRequest) error {
	input.Text = strings.TrimSpace(input.Text)
	if !utf8.ValidString(input.Text) || utf8.RuneCountInString(input.Text) < 2 || utf8.RuneCountInString(input.Text) > 512 || input.Limit < 1 || input.Limit > 25 || len(input.SchemaIDs) < 1 || len(input.SchemaIDs) > 8 || input.Mode != "semantic" && input.Mode != "hybrid" {
		return problem(422, "invalid_semantic_search", "请选择语义或混合模式、一至八个模型，输入2至512字，每次返回1至25条")
	}
	sort.Strings(input.SchemaIDs)
	for i, id := range input.SchemaIDs {
		if !uuidPattern.MatchString(id) || i > 0 && input.SchemaIDs[i-1] == id {
			return problem(422, "invalid_semantic_search", "模型标识无效或重复")
		}
	}
	return nil
}

func (h *handler) semanticScopes(ctx context.Context, p c.Principal, input c.SemanticSearchRequest, rebuild bool) ([]semanticScope, error) {
	var scopes []semanticScope
	for _, id := range input.SchemaIDs {
		current, err := h.current(ctx, p.TenantID, id)
		if err != nil {
			return nil, err
		}
		schema := current.Definition.Schema
		if !semanticStorageEligible(schema) {
			return nil, problem(422, "semantic_storage_unsupported", "语义检索仅支持默认托管单表，请使用已支持的普通全文检索")
		}
		if input.CategoryID != "" && current.Definition.CategoryID != input.CategoryID {
			return nil, problem(422, "search_category_mismatch", "所选模型不属于当前分类")
		}
		decision, err := h.authorize(ctx, p, "instance.query", id)
		if err != nil {
			return nil, err
		}
		if err = h.validateQuerySchema(current.Definition); err != nil {
			return nil, err
		}
		var fields []c.Property
		for _, field := range searchFields(current.Definition, decision) {
			if semanticFieldEligible(field) {
				fields = append(fields, field)
			}
		}
		if len(fields) == 0 {
			return nil, problem(403, "semantic_fields_unavailable", "所选模型没有可检索的已授权全文文本字段")
		}
		if rebuild {
			if _, err = h.authorize(ctx, p, "definition.publish", id); err != nil {
				return nil, err
			}
		}
		scopes = append(scopes, semanticScope{current: current, decision: decision, fields: fields})
	}
	return scopes, nil
}

func compileSemanticScan(scope semanticScope, tenant string, rowsLeft, bytesLeft int, postgres bool) (string, []any, error) {
	d := scope.current.Definition
	table := quote(tableName(d.ID))
	compiler := expressionCompiler{schema: d.Schema, allowed: []string{"*"}}
	if postgres {
		table = "public." + pgManagedIdent(tableName(d.ID))
		compiler.parameter = mappedParameter("postgresql")
	}
	filter, arguments, err := compiler.compile(scope.decision.RowFilter, 0)
	if err != nil {
		return "", nil, err
	}
	columns := []string{"id", "etag"}
	args := make([]any, 0, len(scope.fields)+len(arguments)+2)
	for _, field := range scope.fields {
		col := quote(columnName(field.ID))
		length := "OCTET_LENGTH(" + col + ")"
		// Return the byte count even when the value cannot fit. A NULL
		// projection must not turn an over-budget domain into partial results.
		columns = append(columns, "CASE WHEN "+length+"<=? THEN "+col+" END", length)
		args = append(args, bytesLeft)
	}
	statement := "SELECT " + strings.Join(columns, ",") + " FROM " + table + " WHERE tenant_id=? AND (" + filter + ") ORDER BY id LIMIT ?"
	args = append(args, tenant)
	args = append(args, arguments...)
	return managedSQL(statement, postgres), append(args, rowsLeft+1), nil
}

func (h *handler) readSemanticChunks(ctx context.Context, tx *sql.Tx, p c.Principal, scopes []semanticScope) ([]semanticChunk, error) {
	postgres := h.platformPostgres()
	var chunks []semanticChunk
	rowCount, textBytes := 0, 0
	for _, scope := range scopes {
		if err := h.gate(ctx, tx, p, scope.current); err != nil {
			return nil, err
		}
		if postgres {
			// Verify even empty abstract tables and keep the locks through
			// the final recheck. A warm vector cache cannot bypass this gate.
			if err := verifyPostgresSearchTable(ctx, tx, scope.current.Definition); err != nil {
				return nil, err
			}
		}
		if scope.current.Definition.Schema.Abstract {
			continue
		}
		statement, args, err := compileSemanticScan(scope, p.TenantID, semanticMaxRows-rowCount, semanticMaxTextBytes-textBytes, postgres)
		if err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			rowCount++
			if rowCount > semanticMaxRows {
				rows.Close()
				return nil, problem(422, "semantic_budget", "当前授权检索范围超过1000条记录，请缩小模型范围")
			}
			var id, etag string
			texts := make([]sql.NullString, len(scope.fields))
			lengths := make([]sql.NullInt64, len(scope.fields))
			dest := []any{&id, &etag}
			for i := range texts {
				dest = append(dest, &texts[i], &lengths[i])
			}
			if err = rows.Scan(dest...); err != nil {
				rows.Close()
				return nil, err
			}
			for i, text := range texts {
				if lengths[i].Int64 > int64(semanticMaxTextBytes-textBytes) {
					rows.Close()
					return nil, problem(422, "semantic_budget", "当前检索内容超过2MiB预算，请缩小模型范围")
				}
				textBytes += int(lengths[i].Int64)
				if !text.Valid {
					continue
				}
				for index, part := range splitSemanticText(text.String) {
					if len(chunks) == semanticMaxChunks {
						rows.Close()
						return nil, problem(422, "semantic_budget", "当前检索内容超过1024个文本块，请缩小模型范围")
					}
					hit := c.SemanticHit{SchemaID: scope.current.Definition.ID, SchemaName: scope.current.Definition.Name, RecordID: id, RecordETag: etag, FieldID: scope.fields[i].ID, FieldName: scope.fields[i].Name, ChunkIndex: index, Text: part}
					hit.ID = digest([]any{hit.SchemaID, id, etag, hit.FieldID, index, part})
					chunks = append(chunks, semanticChunk{hit: hit, contentHash: digest(part)})
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return chunks, nil
}

func semanticProviderKey(endpoint ModelEndpoint) string {
	provider := endpoint.Provider
	if provider == "" {
		provider = "openai-compatible"
	}
	return digest([]any{"semantic-400-80-v1", provider, strings.TrimRight(endpoint.BaseURL, "/"), endpoint.Model, endpoint.Revision})
}

func embeddingModelChanged() error {
	return problem(409, "embedding_model_changed", "模型向量维度已改变，请由管理员更新模型名称或revision后重试")
}

func semanticVectorSQL(postgres bool) (lookup, upsert string) {
	table := "af_data_semantic_vectors"
	conflict := " ON DUPLICATE KEY UPDATE content_hash=VALUES(content_hash),vector_json=VALUES(vector_json),updated_at=CURRENT_TIMESTAMP(6)"
	if postgres {
		table = "public." + table
		conflict = " ON CONFLICT (tenant_id,schema_id,entity_id,field_id,chunk_index,provider_key) DO UPDATE SET content_hash=EXCLUDED.content_hash,vector_json=EXCLUDED.vector_json,updated_at=statement_timestamp()"
	}
	lookup = "SELECT content_hash,vector_json FROM " + table + " WHERE tenant_id=? AND schema_id=? AND entity_id=? AND field_id=? AND chunk_index=? AND provider_key=?"
	upsert = "INSERT INTO " + table + " (tenant_id,schema_id,entity_id,field_id,chunk_index,provider_key,content_hash,vector_json) VALUES (?,?,?,?,?,?,?,?)" + conflict
	return managedSQL(lookup, postgres), managedSQL(upsert, postgres)
}

func (h *handler) semanticVectors(ctx context.Context, tx *sql.Tx, tenant string, chunks []semanticChunk, refresh bool) error {
	provider := semanticProviderKey(h.cfg.Semantic.Embedding)
	lookup, upsert := semanticVectorSQL(h.platformPostgres())
	// Check the entire current scope, including rebuilds that skip ranking.
	dimension := 0
	checkDimension := func(vector []float64) error {
		if dimension != 0 && len(vector) != dimension {
			return embeddingModelChanged()
		}
		dimension = len(vector)
		return nil
	}
	missing := []int{}
	for i := range chunks {
		item := &chunks[i]
		if !refresh {
			var hash, encoded string
			err := tx.QueryRowContext(ctx, lookup, tenant, item.hit.SchemaID, item.hit.RecordID, item.hit.FieldID, item.hit.ChunkIndex, provider).Scan(&hash, &encoded)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && hash == item.contentHash && json.Unmarshal([]byte(encoded), &item.vector) == nil {
				var failure error
				item.vector, failure = normalizeEmbedding(item.vector)
				if failure == nil {
					if err := checkDimension(item.vector); err != nil {
						return err
					}
					continue
				}
			}
		}
		missing = append(missing, i)
	}
	for start := 0; start < len(missing); start += 32 {
		end := start + 32
		if end > len(missing) {
			end = len(missing)
		}
		texts := make([]string, end-start)
		for i, index := range missing[start:end] {
			texts[i] = chunks[index].hit.Text
		}
		vectors, err := h.embedTexts(ctx, texts)
		if err != nil {
			return err
		}
		// embedTexts already checked every dimension within this nonempty batch.
		if err := checkDimension(vectors[0]); err != nil {
			return err
		}
		for i, index := range missing[start:end] {
			item := &chunks[index]
			item.vector = vectors[i]
			encoded, _ := json.Marshal(vectors[i])
			// Vectors are a derived cache, not business state. Persist completed
			// chunks independently so a timed-out cold build can resume without
			// committing business reads or returning a partial ranked result.
			_, err = h.cfg.Engine.DB().ExecContext(ctx, upsert, tenant, item.hit.SchemaID, item.hit.RecordID, item.hit.FieldID, item.hit.ChunkIndex, provider, item.contentHash, string(encoded))
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Lexical tokenization is explicit: Latin/number words and CJK bigrams. BM25
// ranks the same fully authorized chunk domain as the vector ranker.
func semanticTerms(text string) []string {
	var out []string
	var word, cjk []rune
	flushWord := func() {
		if len(word) > 0 {
			out = append(out, string(word))
			word = nil
		}
	}
	flushCJK := func() {
		for i := 0; i+1 < len(cjk); i++ {
			out = append(out, string(cjk[i:i+2]))
		}
		if len(cjk) == 1 {
			out = append(out, string(cjk))
		}
		cjk = nil
	}
	for _, r := range strings.ToLower(text) {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			flushWord()
			cjk = append(cjk, r)
		} else if unicode.IsLetter(r) || unicode.IsNumber(r) {
			flushCJK()
			word = append(word, r)
		} else {
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return out
}

func rankSemantic(chunks []semanticChunk, vector []float64, text, mode string, limit int) (c.SemanticSearchResult, error) {
	out := c.SemanticSearchResult{Data: []c.SemanticHit{}, Mode: mode}
	if len(chunks) == 0 {
		return out, nil
	}
	scores, lexical := make([]float64, len(chunks)), make([]float64, len(chunks))
	for i, chunk := range chunks {
		if len(chunk.vector) != len(vector) {
			return out, embeddingModelChanged()
		}
		for j, value := range vector {
			scores[i] += value * chunk.vector[j]
		}
	}
	order := make([]int, len(chunks))
	for i := range order {
		order[i] = i
	}
	sortScores := func(values []float64) {
		sort.Slice(order, func(i, j int) bool {
			a, b := order[i], order[j]
			if values[a] == values[b] {
				return chunks[a].hit.ID < chunks[b].hit.ID
			}
			return values[a] > values[b]
		})
	}
	sortScores(scores)
	if mode == "hybrid" {
		counts, lengths, total := make([]map[string]int, len(chunks)), make([]int, len(chunks)), 0
		frequency := map[string]int{}
		for i, chunk := range chunks {
			counts[i] = map[string]int{}
			for _, term := range semanticTerms(chunk.hit.Text) {
				counts[i][term]++
				lengths[i]++
				total++
			}
			for term := range counts[i] {
				frequency[term]++
			}
		}
		average := math.Max(1, float64(total)/float64(len(chunks)))
		query := map[string]bool{}
		for _, term := range semanticTerms(text) {
			query[term] = true
		}
		for i := range chunks {
			for term := range query {
				tf, df := float64(counts[i][term]), float64(frequency[term])
				if tf > 0 {
					lexical[i] += math.Log(1+(float64(len(chunks))-df+0.5)/(df+0.5)) * tf * 2.2 / (tf + 1.2*(0.25+0.75*float64(lengths[i])/average))
				}
			}
		}
		fused := make([]float64, len(chunks))
		for rank, index := range order {
			fused[index] = 1 / float64(61+rank)
		}
		sortScores(lexical)
		for rank, index := range order {
			if lexical[index] > 0 {
				fused[index] += 1 / float64(61+rank)
			}
		}
		scores = fused
		sortScores(scores)
	}
	out.HasMore = len(chunks) > limit
	for _, index := range order {
		if len(out.Data) == limit {
			break
		}
		hit := chunks[index].hit
		hit.Score = scores[index]
		out.Data = append(out.Data, hit)
	}
	return out, nil
}

func (h *handler) recheckSemantic(ctx context.Context, p c.Principal, scopes []semanticScope) error {
	for _, scope := range scopes {
		if err := h.recheckQuality(ctx, p, scope.current, scope.decision); err != nil {
			return err
		}
	}
	return nil
}

// A fully authorized, unfiltered scan can safely remove vectors whose records
// or fields no longer exist. Filtered readers never erase another user's
// currently hidden cache entries. No source text is stored in this cache.
func (h *handler) pruneSemanticVectors(ctx context.Context, tx *sql.Tx, tenant string, scopes []semanticScope) error {
	for _, scope := range scopes {
		if scope.decision.RowFilter != nil {
			continue
		}
		allFields := true
		for _, field := range searchFields(scope.current.Definition, c.Decision{ReadFields: []string{"*"}}) {
			if !fieldAllowed(scope.decision.ReadFields, field.ID) {
				allFields = false
			}
		}
		if !allFields {
			continue
		}
		schemaID := scope.current.Definition.ID
		args := []any{tenant, schemaID}
		placeholders := []string{}
		for _, field := range scope.fields {
			args = append(args, field.ID)
			placeholders = append(placeholders, "?")
		}
		removedField := "field_id NOT IN (" + strings.Join(placeholders, ",") + ")"
		if h.platformPostgres() {
			// Use the transaction that verified and locked the managed table.
			// A second connection could wait behind conflicting DDL on it.
			statement := "DELETE FROM public.af_data_semantic_vectors AS v WHERE v.tenant_id=? AND v.schema_id=? AND (v." + removedField +
				" OR NOT EXISTS (SELECT 1 FROM public." + pgManagedIdent(tableName(schemaID)) + " AS r WHERE r.tenant_id=v.tenant_id AND r.id=v.entity_id))"
			if _, err := tx.ExecContext(ctx, h.platformBind(statement), args...); err != nil {
				return err
			}
			continue
		}
		_, err := h.cfg.Engine.DB().ExecContext(ctx, "DELETE v FROM af_data_semantic_vectors v LEFT JOIN "+quote(tableName(schemaID))+" r ON r.tenant_id=v.tenant_id AND r.id=v.entity_id WHERE v.tenant_id=? AND v.schema_id=? AND r.id IS NULL", tenant, schemaID)
		if err != nil {
			return err
		}
		_, err = h.cfg.Engine.DB().ExecContext(ctx, "DELETE FROM af_data_semantic_vectors WHERE tenant_id=? AND schema_id=? AND "+removedField, args...)
		if err != nil {
			return err
		}
	}
	return nil
}

func (h *handler) semanticSearchHTTP(w http.ResponseWriter, r *http.Request) {
	h.semanticHTTP(w, r, false)
}

func (h *handler) knowledgeAskHTTP(w http.ResponseWriter, r *http.Request) {
	h.semanticHTTP(w, r, true)
}

func (h *handler) semanticHTTP(w http.ResponseWriter, r *http.Request, answer bool) {
	w.Header().Set("Cache-Control", "no-store")
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.cfg.Semantic == nil || h.cfg.Engine == nil {
		writeError(w, problem(503, "semantic_unconfigured", "语义检索未配置，请联系管理员或使用普通全文检索"))
		return
	}
	if answer && h.cfg.Semantic.Answer == (ModelEndpoint{}) {
		writeError(w, problem(503, "knowledge_unconfigured", "知识问答模型未配置，当前仍可使用检索"))
		return
	}
	var input c.SemanticSearchRequest
	if err = decode(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	if err = validateSemanticRequest(&input); err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	scopes, err := h.semanticScopes(ctx, p, input, false)
	if err != nil {
		writeError(w, err)
		return
	}
	tx, err := h.cfg.Engine.DB().BeginTx(ctx, nil)
	if err != nil {
		writeError(w, err)
		return
	}
	defer tx.Rollback()
	chunks, err := h.readSemanticChunks(ctx, tx, p, scopes)
	if err == nil {
		err = h.recheckSemantic(ctx, p, scopes)
	}
	if err == nil {
		err = h.semanticVectors(ctx, tx, p.TenantID, chunks, false)
	}
	var result c.SemanticSearchResult
	if err == nil {
		var vectors [][]float64
		vectors, err = h.embedTexts(ctx, []string{input.Text})
		if err == nil {
			result, err = rankSemantic(chunks, vectors[0], input.Text, input.Mode, input.Limit)
		}
	}
	var knowledge c.KnowledgeAnswer
	if err == nil && answer {
		if err = h.recheckSemantic(ctx, p, scopes); err == nil {
			knowledge, err = h.generateKnowledge(ctx, input.Text, result.Data)
		}
	}
	if err == nil {
		err = h.recheckSemantic(ctx, p, scopes)
	}
	if err == nil {
		err = h.pruneSemanticVectors(ctx, tx, p.TenantID, scopes)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if answer {
		writeJSON(w, 200, knowledge)
	} else {
		writeJSON(w, 200, result)
	}
}

func (h *handler) semanticRebuildHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.cfg.Semantic == nil || h.cfg.Engine == nil {
		writeError(w, problem(503, "semantic_unconfigured", "语义检索未配置"))
		return
	}
	var empty struct{}
	if err = decode(w, r, &empty); err != nil {
		writeError(w, err)
		return
	}
	input := c.SemanticSearchRequest{SchemaIDs: []string{r.PathValue("schemaId")}}
	if !uuidPattern.MatchString(input.SchemaIDs[0]) {
		writeError(w, problem(422, "invalid_semantic_search", "模型标识无效"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	scopes, err := h.semanticScopes(ctx, p, input, true)
	if err != nil {
		writeError(w, err)
		return
	}
	if r.Header.Get("If-Match") != strconv.Quote(scopes[0].current.ETag) || len(r.Header.Values("If-Match")) != 1 {
		writeError(w, problem(412, "etag_mismatch", "重建需要当前模型的强If-Match"))
		return
	}
	tx, err := h.cfg.Engine.DB().BeginTx(ctx, nil)
	if err != nil {
		writeError(w, err)
		return
	}
	defer tx.Rollback()
	chunks, err := h.readSemanticChunks(ctx, tx, p, scopes)
	if err == nil {
		err = h.recheckSemantic(ctx, p, scopes)
	}
	if err == nil {
		err = h.semanticVectors(ctx, tx, p.TenantID, chunks, false)
	}
	if err == nil {
		_, err = h.authorize(ctx, p, "definition.publish", scopes[0].current.Definition.ID)
	}
	if err == nil {
		err = h.recheckSemantic(ctx, p, scopes)
	}
	if err == nil {
		err = h.pruneSemanticVectors(ctx, tx, p.TenantID, scopes)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, c.SemanticIndexResult{SchemaID: input.SchemaIDs[0], IndexedChunks: len(chunks), Scope: "current-authorization"})
}
