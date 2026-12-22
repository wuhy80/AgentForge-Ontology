package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) recheck(ctx context.Context, p c.Principal, operation, id string, previous c.Decision) error {
	now, err := h.authorize(ctx, p, operation, id)
	if err != nil {
		return err
	}
	if digest(now) != digest(previous) {
		return problem(409, "authorization_changed", "授权已改变，请重新提交")
	}
	return nil
}
func projection(s *c.Schema, allowed []string) []c.Property {
	out := []c.Property{}
	for _, f := range s.Properties {
		if fieldAllowed(allowed, f.ID) {
			out = append(out, f)
		}
	}
	return out
}
func projectInstance(in c.Instance, allowed []string) c.Instance {
	out := in
	out.Values = map[string]json.RawMessage{}
	for id, v := range in.Values {
		if fieldAllowed(allowed, id) {
			out.Values[id] = v
		}
	}
	return out
}

func selectInstance(ctx context.Context, tx *sql.Tx, d c.Definition, tenant, id string, filter *c.Expression, lock bool) (c.Instance, error) {
	return selectManagedInstance(ctx, tx, d, tenant, id, filter, lock, false)
}

func selectManagedInstance(ctx context.Context, tx *sql.Tx, d c.Definition, tenant, id string, filter *c.Expression, lock, postgres bool) (c.Instance, error) {
	return selectManagedFields(ctx, tx, d, storedProperties(d.Schema.Properties), tenant, id, filter, lock, postgres)
}

func selectInstanceFields(ctx context.Context, tx *sql.Tx, d c.Definition, fields []c.Property, tenant, id string, filter *c.Expression, lock bool) (c.Instance, error) {
	return selectManagedFields(ctx, tx, d, fields, tenant, id, filter, lock, false)
}

func selectManagedFields(ctx context.Context, tx *sql.Tx, d c.Definition, fields []c.Property, tenant, id string, filter *c.Expression, lock, postgres bool) (c.Instance, error) {
	if d.Schema != nil && d.Schema.Abstract {
		return c.Instance{}, problem(404, "not_found", "实例不存在或不可访问")
	}
	out := c.Instance{SchemaID: d.ID, Values: map[string]json.RawMessage{}}
	compiler := expressionCompiler{schema: d.Schema, allowed: []string{"*"}}
	condition, args, err := compiler.compile(filter, 0)
	if err != nil {
		return out, err
	}
	columns := []string{"`id`", "`etag`"}
	for _, p := range fields {
		columns = append(columns, quote(columnName(p.ID)))
	}
	query := "SELECT " + strings.Join(columns, ",") + " FROM " + quote(tableName(d.ID)) + " WHERE `tenant_id`=? AND `id`=? AND (" + condition + ")"
	if lock {
		query += " FOR UPDATE"
	}
	allArgs := []any{tenant, id}
	allArgs = append(allArgs, args...)
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	err = tx.QueryRowContext(ctx, managedSQL(query, postgres), allArgs...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return out, problem(404, "not_found", "实例不存在或不可访问")
	}
	if err != nil {
		return out, err
	}
	budget, err := newQueryBudget(nil)
	if err != nil {
		return out, err
	}
	if err = budget.checkDatabaseRow(values); err != nil {
		return out, err
	}
	out.ID = dbString(values[0])
	out.ETag = dbString(values[1])
	for i, p := range fields {
		raw, e := managedReadValue(p, values[i+2], postgres)
		if e != nil {
			return out, e
		}
		out.Values[p.ID] = raw
	}
	if err = budget.add(out); err != nil {
		return out, err
	}
	return out, nil
}

// PostgreSQL NUMERIC admits NaN even with declared precision. Reject
// non-finite or out-of-contract values before emitting a row or cursor.
func managedReadValue(field c.Property, value any, postgres bool) (json.RawMessage, error) {
	raw, err := rawDatabaseValue(field, value)
	if postgres && value != nil && (field.DataType == "decimal" || field.DataType == "timestamp") {
		if err == nil {
			_, err = typedValue(field, raw)
		}
		if err != nil {
			return nil, problem(422, "invalid_value", "数据库值超出托管属性支持的范围")
		}
	}
	return raw, err
}

func dbString(v any) string {
	switch x := v.(type) {
	case []byte:
		return string(x)
	case string:
		return x
	}
	return ""
}

func buildValues(s *c.Schema, input map[string]json.RawMessage, base map[string]json.RawMessage, allowed []string, creating bool) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	for k, v := range base {
		out[k] = v
	}
	bound := map[string]bool{}
	for key, raw := range input {
		p, ok := findProjectionProperty(s, key)
		if !ok {
			return nil, problem(422, "unknown_field", "写入包含未知属性")
		}
		if bound[p.ID] {
			return nil, problem(422, "duplicate_field", "同一属性不能同时按名称和 ID 写入")
		}
		bound[p.ID] = true
		if p.FileKind != "" {
			return nil, problem(422, "file_property_endpoint_required", "文件属性须通过文件接口修改")
		}
		if p.ReadOnly || !fieldAllowed(allowed, p.ID) {
			return nil, problem(403, "forbidden_field", "属性只读或不允许写入")
		}
		if _, err := typedValue(p, raw); err != nil {
			return nil, fieldProblem(p.ID, err)
		}
		if err := enumWriteValue(p, raw); err != nil {
			return nil, fieldProblem(p.ID, err)
		}
		out[p.ID] = raw
	}
	if creating {
		for _, p := range storedProperties(s.Properties) {
			if _, ok := out[p.ID]; ok {
				continue
			}
			if len(p.Default) > 0 {
				if err := enumWriteValue(p, p.Default); err != nil {
					return nil, err
				}
				out[p.ID] = p.Default
			} else if !p.Required && p.Nullable {
				out[p.ID] = json.RawMessage("null")
			} else {
				if fieldAllowed(allowed, p.ID) {
					return nil, fieldProblem(p.ID, problem(422, "missing_field", "请填写必填属性"))
				}
				return nil, problem(422, "missing_field", "缺少必填属性或模型要求的值")
			}
		}
	}
	return out, nil
}

// Check new-row constraints through the same typed SQL compiler. Constants are
// bound into a one-row derived relation, so SQL three-valued logic stays intact.
func checkNewRow(ctx context.Context, tx *sql.Tx, s *c.Schema, values map[string]json.RawMessage, dec c.Decision) error {
	filter := dec.NewRowFilter
	if filter == nil {
		filter = dec.RowFilter
	}
	return checkRowFilter(ctx, tx, s, values, filter)
}

func checkRowFilter(ctx context.Context, tx *sql.Tx, s *c.Schema, values map[string]json.RawMessage, filter *c.Expression) error {
	if filter == nil {
		return nil
	}
	compiler := expressionCompiler{schema: s, allowed: []string{"*"}}
	condition, conditionArgs, err := compiler.compile(filter, 0)
	if err != nil {
		return err
	}
	cols := []string{}
	args := []any{}
	for _, p := range storedProperties(s.Properties) {
		raw, ok := values[p.ID]
		if !ok {
			return problem(422, "missing_field", "新行属性不完整")
		}
		v, e := typedValue(p, raw)
		if e != nil {
			return e
		}
		t, _ := sqlType(p)
		cast := "CAST(? AS CHAR CHARACTER SET utf8mb4) COLLATE utf8mb4_0900_bin"
		switch p.DataType {
		case "decimal":
			cast = "CAST(? AS " + t + ")"
		case "int64", "boolean":
			cast = "CAST(? AS SIGNED)"
		case "timestamp":
			cast = "CAST(? AS DATETIME(6))"
		}
		cols = append(cols, cast+" AS "+quote(columnName(p.ID)))
		args = append(args, v)
	}
	args = append(conditionArgs, args...)
	var allowed bool
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(("+condition+"),FALSE) FROM (SELECT "+strings.Join(cols, ",")+") AS candidate", args...).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return problem(403, "forbidden_row", "数据不满足当前授权行条件")
	}
	return nil
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	h.singleMutationHTTP(w, r, "create")
}

func (h *handler) read(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	current, err := h.current(r.Context(), p.TenantID, r.PathValue("schemaId"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err = validateSchema(current.Definition); err != nil {
		writeError(w, err)
		return
	}
	dec, err := h.authorize(r.Context(), p, "instance.read", current.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if current.Definition.Schema.StorageBinding != nil {
		query := c.QuerySpec{From: c.Source{SchemaID: current.Definition.ID}, Page: c.Page{Limit: 1}}
		for _, property := range projection(current.Definition.Schema, dec.ReadFields) {
			query.Select = append(query.Select, property.ID)
		}
		result, err := h.queryMapped(r.Context(), p, current, dec, query, r.PathValue("entityId"), "instance.read")
		if err != nil {
			writeError(w, err)
			return
		}
		if len(result.Data) != 1 {
			writeError(w, problem(404, "not_found", "实例不存在或不可访问"))
			return
		}
		w.Header().Set("ETag", `"`+result.Data[0].ETag+`"`)
		writeJSON(w, 200, result.Data[0])
		return
	}
	if !uuidPattern.MatchString(r.PathValue("entityId")) {
		writeError(w, problem(404, "not_found", "实例不存在或不可访问"))
		return
	}
	var out c.Instance
	var projected []c.Property
	for _, f := range current.Definition.Schema.Properties {
		if isRelationCalculation(f) && fieldAllowed(dec.ReadFields, f.ID) {
			projected = append(projected, f)
		}
	}
	if h.platformPostgres() && len(projected) > 0 {
		writeError(w, problem(422, "unsupported_calculation", "PostgreSQL 暂不支持关系汇总属性"))
		return
	}
	rollups, err := h.planRelationCalculations(r.Context(), p, current, projected, true)
	if err != nil {
		writeError(w, err)
		return
	}
	err = h.cfg.Engine.WithTx(r.Context(), func(tx *sql.Tx) error {
		if err := h.gateRollups(r.Context(), tx, p, current, rollups); err != nil {
			return err
		}
		var e error
		fields := storedProperties(current.Definition.Schema.Properties)
		for _, field := range current.Definition.Schema.Properties {
			if storedCalculation(field) && readableCalculation(field, dec.ReadFields) {
				fields = append(fields, field)
			}
		}
		out, e = selectManagedFields(r.Context(), tx, current.Definition, fields, p.TenantID, r.PathValue("entityId"), dec.RowFilter, false, h.platformPostgres())
		if e != nil {
			return e
		}
		if err := applyRelationCalculations(r.Context(), tx, []c.Instance{out}, rollups); err != nil {
			return err
		}
		if err := h.recheckRollups(r.Context(), p, rollups); err != nil {
			return err
		}
		if err := h.recheck(r.Context(), p, "instance.read", current.Definition.ID, dec); err != nil {
			return err
		}
		return h.recheckEnums(r.Context(), current)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	visible := projectInstance(out, dec.ReadFields)
	for _, field := range current.Definition.Schema.Properties {
		if field.Calculation != nil && !storedCalculation(field) && !isRelationCalculation(field) && readableCalculation(field, dec.ReadFields) {
			value, err := calculateProperty(field, out.Values)
			if err != nil {
				writeError(w, err)
				return
			}
			visible.Values[field.ID] = value
		}
	}
	w.Header().Set("ETag", `"`+out.ETag+`"`)
	writeJSON(w, 200, visible)
}

func (h *handler) patch(w http.ResponseWriter, r *http.Request)  { h.change(w, r, false) }
func (h *handler) delete(w http.ResponseWriter, r *http.Request) { h.change(w, r, true) }
func (h *handler) change(w http.ResponseWriter, r *http.Request, deleting bool) {
	operation := "update"
	if deleting {
		operation = "delete"
	}
	h.singleMutationHTTP(w, r, operation)
}

func emit(ctx context.Context, tx *sql.Tx, tenant, event string, instance c.Instance) error {
	return emitPlatformEvent(ctx, tx, tenant, event, instance, false)
}

func emitPlatformEvent(ctx context.Context, tx *sql.Tx, tenant, event string, instance c.Instance, postgres bool) error {
	payload, _ := json.Marshal(instance)
	id, body := c.NewID(), string(payload)
	defer createTiming(ctx).stage(createEventSQL)()
	_, err := tx.ExecContext(ctx, managedSQL("INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload) VALUES (?,?,?,?,?,?)", postgres), id, tenant, instance.SchemaID, instance.ID, event, body)
	return err
}

func (h *handler) query(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var req c.QuerySpec
	if err = decode(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	result, err := h.executeQuery(r.Context(), p, req)
	if err != nil {
		writeError(w, err)
		return
	}
	// Cursor continuations share this endpoint with OntologySQL; logical result
	// descriptions must not reintroduce physical mappings on subsequent pages.
	result.Fields = safeQueryProperties(result.Fields)
	writeJSON(w, 200, result)
}

// All query frontends enter this path. A bound QuerySpec is a query description,
// never an authorization token: current definitions and decisions are re-read.
func (h *handler) executeQuery(ctx context.Context, p c.Principal, req c.QuerySpec) (out c.QueryResult, err error) {
	ctx, req, err = h.freezeQueryTime(ctx, req)
	if err != nil {
		return out, err
	}
	defer func() {
		if err != nil {
			return
		}
		out.AsOf = req.AsOf
		if out.NextCursor != "" && req.AsOf != "" {
			var cursor pageCursor
			cursor, err = parseBoundCursor(h.cfg.CursorSecret, out.NextCursor, false)
			if err == nil {
				cursor.AsOf = req.AsOf
				out.NextCursor, err = signCursor(h.cfg.CursorSecret, cursor)
			}
		}
	}()
	postgres := h.platformPostgres()
	if postgres && req.IncludeSubtypes {
		return c.QueryResult{}, problem(422, "unsupported", "PostgreSQL 平台暂不支持包含子类型的查询")
	}
	if req.IncludeSubtypes {
		return h.querySubtypes(ctx, p, req)
	}
	if err := validateRelationFilter(req); err != nil {
		return c.QueryResult{}, err
	}
	if req.Rows != nil {
		return h.executeRowQuery(ctx, p, req)
	}
	if req.Aggregate != nil {
		current, err := h.resolve(ctx, p, req.From)
		if err != nil {
			return c.QueryResult{}, err
		}
		decision, err := h.authorize(ctx, p, "instance.query", current.Definition.ID)
		if err != nil {
			return c.QueryResult{}, err
		}
		return h.queryAggregate(ctx, p, current, decision, req)
	}
	current, err := h.resolve(ctx, p, req.From)
	if err != nil {
		return c.QueryResult{}, err
	}
	dec, err := h.authorize(ctx, p, "instance.query", current.Definition.ID)
	if err != nil {
		return c.QueryResult{}, err
	}
	if req.Via != nil {
		return h.queryLink(ctx, p, current, dec, req)
	}
	if req.Relation != nil {
		return h.queryRelation(ctx, p, current, dec, req)
	}
	if current.Definition.Schema != nil && current.Definition.Schema.StorageBinding != nil {
		return h.queryMapped(ctx, p, current, dec, req, "", "instance.query")
	}
	var projected []c.Property
	for _, key := range req.Select {
		if field, ok := findProjectionProperty(current.Definition.Schema, key); ok && isRelationCalculation(field) {
			if !fieldAllowed(dec.ReadFields, field.ID) {
				return c.QueryResult{}, problem(403, "forbidden_field", "无权读取该属性")
			}
			projected = append(projected, field)
		}
	}
	if len(projected) > 8 {
		return c.QueryResult{}, problem(422, "calculation_relation_budget", "单次查询最多投影8个关系汇总")
	}
	if postgres && len(projected) > 0 {
		return c.QueryResult{}, problem(422, "unsupported_calculation", "PostgreSQL 暂不支持关系汇总属性")
	}
	rollups, err := h.planRelationCalculations(ctx, p, current, projected, false)
	if err != nil {
		return c.QueryResult{}, err
	}
	bound := rollupDecision(dec, rollups)
	compiled, err := compileManagedQuery(current.Definition, current.ETag, p, bound, req, h.cfg.CursorSecret, nil, postgres)
	if err != nil {
		return c.QueryResult{}, err
	}
	result := c.QueryResult{Data: []c.Instance{}, Fields: compiled.Projection}
	budget, err := newQueryBudget(safeQueryProperties(compiled.Projection))
	if err != nil {
		return result, err
	}
	var lastValue json.RawMessage
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.gateRollups(ctx, tx, p, current, rollups); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, compiled.SQL, compiled.Args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			values := make([]any, len(compiled.ScanFields)+2)
			dest := make([]any, len(values))
			for i := range values {
				dest[i] = &values[i]
			}
			if err = rows.Scan(dest...); err != nil {
				return err
			}
			if len(result.Data) == compiled.Limit {
				result.HasMore = true
				break
			}
			if err = budget.checkDatabaseRow(values); err != nil {
				return err
			}
			item := c.Instance{ID: dbString(values[0]), ETag: dbString(values[1]), SchemaID: current.Definition.ID, Values: map[string]json.RawMessage{}}
			scanned := make(map[string]json.RawMessage, len(compiled.ScanFields))
			for i, f := range compiled.ScanFields {
				raw, e := managedReadValue(f, values[i+2], postgres)
				if e != nil {
					return e
				}
				if compiled.Sort != nil && f.ID == compiled.Sort.ID {
					lastValue = raw
				}
				scanned[f.ID] = raw
			}
			for _, selected := range compiled.Projection {
				if isRelationCalculation(selected) {
					continue
				}
				if selected.Calculation == nil || storedCalculation(selected) {
					item.Values[selected.ID] = scanned[selected.ID]
					continue
				}
				raw, err := calculateProperty(selected, scanned)
				if err != nil {
					return err
				}
				item.Values[selected.ID] = raw
			}
			if err = budget.add(item); err != nil {
				return err
			}
			result.Data = append(result.Data, item)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if err := applyRelationCalculations(ctx, tx, result.Data, rollups); err != nil {
			return err
		}
		if err := h.recheckRollups(ctx, p, rollups); err != nil {
			return err
		}
		if err := h.recheck(ctx, p, "instance.query", current.Definition.ID, dec); err != nil {
			return err
		}
		return h.recheckEnums(ctx, current)
	})
	if err != nil {
		return c.QueryResult{}, err
	}
	if result.HasMore && len(result.Data) > 0 {
		result.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{Fingerprint: compiled.Fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: current.Definition.ID, Digest: current.ETag, Authorization: digest(bound), LastID: result.Data[len(result.Data)-1].ID, LastValue: lastValue, Expires: time.Now().Add(time.Hour).Unix()})
		if err != nil {
			return c.QueryResult{}, err
		}
	}
	return result, nil
}
