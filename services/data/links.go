package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) registerLinks(mux *http.ServeMux) {
	mux.HandleFunc("POST /data/links/{linkId}/instances", h.createLinkInstance)
	mux.HandleFunc("GET /data/links/{linkId}/instances", h.listLinkInstances)
	for _, method := range []string{"GET", "POST", "PUT"} {
		mux.HandleFunc(method+" /data/links/{linkId}/order", h.linkOrder)
	}
	mux.HandleFunc("GET /data/links/{linkId}/write-capabilities", h.linkWriteCapabilities)
	mux.HandleFunc("GET /data/links/{linkId}/neighborhood", h.linkNeighborhood)
	mux.HandleFunc("DELETE /data/links/{linkId}/instances/{edgeId}", h.changeLinkInstance)
	mux.HandleFunc("PUT /data/links/{linkId}/instances/{edgeId}/values", h.changeLinkInstance)
	mux.HandleFunc("PUT /data/links/{linkId}/instances/{edgeId}/validity", h.changeLinkValidity)
}

func (h *handler) authorizeLink(ctx context.Context, p c.Principal, operation, id string) (c.Decision, error) {
	decision, err := h.authorizeKind(ctx, p, operation, id, c.KindLink)
	if err != nil {
		return decision, err
	}
	if decision.RowFilter != nil || decision.NewRowFilter != nil {
		return decision, problem(422, "unsupported_link_policy", "当前 Link 不支持关系行条件")
	}
	if err := c.ValidateLinkGrant(operation, id, decision.LinkPropertyScope, decision.ReadFields, decision.WriteFields); err != nil {
		return decision, problem(422, "unsupported_link_policy", err.Error())
	}
	if !decision.LinkPropertyScope {
		if len(decision.ReadFields) == 0 {
			decision.ReadFields = []string{"*"}
		}
		if len(decision.WriteFields) == 0 {
			decision.WriteFields = []string{"*"}
		}
	}
	return decision, nil
}

func (h *handler) recheckLink(ctx context.Context, p c.Principal, operation, id string, previous c.Decision) error {
	now, err := h.authorizeLink(ctx, p, operation, id)
	if err != nil {
		return err
	}
	if digest(now) != digest(previous) {
		return problem(409, "authorization_changed", "关系授权已改变，请重新提交")
	}
	return nil
}

func (h *handler) currentLink(ctx context.Context, p c.Principal, id string) (c.CurrentDefinition, error) {
	return h.currentScopedLink(ctx, p, id, "")
}

func (h *handler) currentScopedLink(ctx context.Context, p c.Principal, id, contextID string) (c.CurrentDefinition, error) {
	return h.currentLinkWithScope(ctx, p, id, contextID, nil)
}

func (h *handler) currentLinkDefinition(ctx context.Context, p c.Principal, id string) (c.CurrentDefinition, error) {
	current, err := h.current(ctx, p.TenantID, id)
	if err == nil {
		err = validateLinkDefinition(current.Definition)
	}
	return current, err
}

func (h *handler) currentLinkWithScope(ctx context.Context, p c.Principal, id, contextID string, ref *c.TransactionResultReference) (c.CurrentDefinition, error) {
	current, err := h.currentLinkDefinition(ctx, p, id)
	if err != nil {
		return current, err
	}
	scoped := current.Definition.Link.ContextSchemaID != ""
	if ref != nil {
		if !scoped || contextID != "" || !validWriteKey(ref.ClientKey) {
			return current, problem(422, "invalid_link_context", "上下文引用只适用于有上下文的关系，须提供有效 clientKey 且不能同时提供 contextId")
		}
		return current, nil
	}
	if scoped != (contextID != "") || scoped && !uuidPattern.MatchString(contextID) {
		return current, problem(422, "invalid_link_context", "此操作必须与关系定义的上下文一致，并提供有效上下文实例 ID")
	}
	return current, nil
}

func linkDirection(plan *linkPlan, direction string) (c.CurrentDefinition, c.CurrentDefinition, error) {
	if direction == "out" {
		return plan.source, plan.target, nil
	}
	if direction == "in" {
		return plan.target, plan.source, nil
	}
	return c.CurrentDefinition{}, c.CurrentDefinition{}, problem(422, "invalid_link_direction", "关系查询方向必须为 out 或 in")
}

func linkBoundDecision(target, origin, link c.Decision, plan *linkPlan, current c.CurrentDefinition) c.Decision {
	bound := target
	physical := []string{}
	for _, table := range append(append([]*mappedTable(nil), plan.sourceTables...), plan.targetTables...) {
		physical = append(physical, table.locator()+table.source.ETag+table.catalog.Signature+sourceVersionSignature(table.source))
	}
	if plan.junction != nil {
		physical = append(physical, plan.junction.locator()+plan.junction.catalog.Signature+sourceVersionSignature(plan.junction.source))
	}
	bound.State = digest(struct {
		Target, Origin, Link                   c.Decision
		LinkDigest, SourceDigest, TargetDigest string
		Physical                               []string
	}{target, origin, link, current.ETag, enumQueryFingerprint(plan.source.ETag, plan.source.Definition), enumQueryFingerprint(plan.target.ETag, plan.target.Definition), physical})
	if plan.contextModel != nil {
		bound.State = digest([]any{bound.State, plan.contextID, plan.contextModel.ETag, plan.contextDecision})
	}
	return bound
}

func linkAliasColumn(table *mappedTable, alias, name string) string {
	return table.quoted(alias) + "." + table.quoted(name)
}
func linkExactColumn(table *mappedTable, column string, key c.SourceColumn) string {
	if sourceKeyType(key) == "string" {
		if table.source.Driver == "mysql" {
			return "BINARY " + column
		}
		return "convert_to(CAST(" + column + " AS text),'UTF8')"
	}
	return column
}
func linkAliasFilter(tables []*mappedTable, alias string) func(c.Property) (string, error) {
	return func(property c.Property) (string, error) {
		column, err := mappedFilterColumn(tables)(property)
		if err != nil {
			return "", err
		}
		return strings.ReplaceAll(column, tables[0].quoted(property.Mapping.Column), linkAliasColumn(tables[0], alias, property.Mapping.Column)), nil
	}
}

func managedLinkPredicate(ctx context.Context, plan *linkPlan, direction, anchor string, originDecision c.Decision, filter *c.Expression) (sqlPredicate, error) {
	origin, target, err := linkDirection(plan, direction)
	if err != nil {
		return sqlPredicate{}, err
	}
	fromCol, toCol := "source_id", "target_id"
	if direction == "in" {
		fromCol, toCol = toCol, fromCol
	}
	compiler := expressionCompiler{schema: origin.Definition.Schema, allowed: []string{"*"}, column: func(property c.Property) (string, error) {
		return "`af_link_origin`." + quote(columnName(property.ID)), nil
	}}
	condition, args, err := compiler.compile(originDecision.RowFilter, 0)
	if err != nil {
		return sqlPredicate{}, err
	}
	condition, args, err = appendLinkFilter(compiler, originDecision, filter, condition, args)
	if err != nil {
		return sqlPredicate{}, err
	}
	where := "`af_link_edge`.`tenant_id`=?"
	params := []any{plan.definition.TenantID}
	if plan.contextID != "" {
		where += " AND `af_link_edge`.`context_id`=?"
		params = append(params, plan.contextID)
	}
	if anchor != "" {
		where += " AND `af_link_edge`." + quote(fromCol) + "=?"
		params = append(params, anchor)
	}
	if condition, values := temporalLinkPredicate(plan.definition.Link, "af_link_edge", temporalQueryTime(ctx)); condition != "" {
		where += " AND " + condition
		params = append(params, values...)
	}
	sql := "EXISTS (SELECT 1 FROM " + quote(linkTableName(plan.definition.ID)) + " AS `af_link_edge` JOIN " + quote(tableName(origin.Definition.ID)) + " AS `af_link_origin` ON `af_link_origin`.`tenant_id`=`af_link_edge`.`tenant_id` AND `af_link_origin`.`id`=`af_link_edge`." + quote(fromCol) + " WHERE " + where + " AND `af_link_edge`." + quote(toCol) + "=" + quote(tableName(target.Definition.ID)) + ".`id` AND (" + condition + "))"
	return sqlPredicate{SQL: sql, Args: append(params, args...)}, nil
}

func externalLinkPredicate(plan *linkPlan, direction, anchor string, originDecision c.Decision, filter *c.Expression) (sqlPredicate, error) {
	originTables, targetTables := plan.sourceTables, plan.targetTables
	if direction == "in" {
		originTables, targetTables = targetTables, originTables
	} else if direction != "out" {
		return sqlPredicate{}, problem(422, "invalid_link_direction", "关系方向必须为out或in")
	}
	origin, target := originTables[0], targetTables[0]
	compiler := expressionCompiler{schema: plan.source.Definition.Schema, allowed: []string{"*"}, column: linkAliasFilter(originTables, "af_link_origin"), parameter: mappedParameter(origin.source.Driver)}
	if direction == "in" {
		compiler.schema = plan.target.Definition.Schema
	}
	condition, authArgs, err := compiler.compile(originDecision.RowFilter, 0)
	if err != nil {
		return sqlPredicate{}, err
	}
	condition, authArgs, err = appendLinkFilter(compiler, originDecision, filter, condition, authArgs)
	if err != nil {
		return sqlPredicate{}, err
	}
	originKey, _ := origin.column(origin.keyColumn)
	targetKey, _ := target.column(target.keyColumn)
	originID := linkExactColumn(origin, linkAliasColumn(origin, "af_link_origin", origin.keyColumn), originKey)
	targetID := linkExactColumn(target, target.qualified()+"."+target.quoted(target.keyColumn), targetKey)
	conditions := []string{"(" + condition + ")"}
	args := authArgs
	if anchor != "" {
		keyArg, err := mappedKeyArgument(origin, anchor)
		if err != nil {
			return sqlPredicate{}, err
		}
		_, mark := mappedKeySQL(origin)
		conditions = append(conditions, originID+"="+mark)
		args = append(args, keyArg)
	}
	if origin.tenantColumn != "" {
		conditions = append(conditions, linkExactColumn(origin, linkAliasColumn(origin, "af_link_origin", origin.tenantColumn), c.SourceColumn{DataType: "string"})+"="+sourceExactStringParameter(origin))
		args = append(args, plan.definition.TenantID)
	}
	from := origin.qualified() + " AS " + origin.quoted("af_link_origin")
	b := plan.definition.Link.StorageBinding
	if b.Mode == "junction" {
		j := plan.junction
		originCol, targetCol := b.SourceColumn, b.TargetColumn
		if direction == "in" {
			originCol, targetCol = targetCol, originCol
		}
		from = j.qualified() + " AS " + j.quoted("af_link_edge") + " JOIN " + from + " ON " + linkExactColumn(j, linkAliasColumn(j, "af_link_edge", originCol), originKey) + "=" + originID
		conditions = append(conditions, linkExactColumn(j, linkAliasColumn(j, "af_link_edge", targetCol), targetKey)+"="+targetID)
		if j.tenantColumn != "" {
			conditions = append(conditions, linkExactColumn(j, linkAliasColumn(j, "af_link_edge", j.tenantColumn), c.SourceColumn{DataType: "string"})+"="+sourceExactStringParameter(j))
			args = append(args, plan.definition.TenantID)
		}
	} else {
		originHolds := (b.ForeignKeySide == "source" && direction == "out") || (b.ForeignKeySide == "target" && direction == "in")
		if originHolds {
			conditions = append(conditions, linkExactColumn(origin, linkAliasColumn(origin, "af_link_origin", b.ForeignKeyColumn), targetKey)+"="+targetID)
		} else {
			conditions = append(conditions, linkExactColumn(target, target.qualified()+"."+target.quoted(b.ForeignKeyColumn), originKey)+"="+originID)
		}
	}
	return sqlPredicate{SQL: "EXISTS (SELECT 1 FROM " + from + " WHERE " + strings.Join(conditions, " AND ") + ")", Args: args}, nil
}

func appendLinkFilter(compiler expressionCompiler, decision c.Decision, filter *c.Expression, condition string, args []any) (string, []any, error) {
	if filter == nil {
		return condition, args, nil
	}
	compiler.allowed, compiler.nodes = decision.ReadFields, 0
	sql, values, err := compiler.compile(filter, 0)
	if err != nil {
		return "", nil, err
	}
	return "(" + condition + ") AND (" + sql + ")", append(args, values...), nil
}

func (h *handler) queryLink(ctx context.Context, p c.Principal, target c.CurrentDefinition, targetDecision c.Decision, query c.QuerySpec) (c.QueryResult, error) {
	var result c.QueryResult
	via := query.Via
	if via == nil || !uuidPattern.MatchString(via.LinkID) || via.InstanceID == "" || len(via.InstanceID) > 1024 {
		return result, problem(422, "invalid_link_query", "关系查询需要有效的关系、方向和起点实例")
	}
	current, err := h.currentScopedLink(ctx, p, via.LinkID, via.ContextID)
	if err != nil {
		return result, err
	}
	linkDecision, err := h.authorizeLink(ctx, p, "link.query", current.Definition.ID)
	if err != nil {
		return result, err
	}
	plan, err := h.scopedLinkPlan(ctx, p, current, via.ContextID)
	if err != nil {
		return result, err
	}
	defer plan.close()
	origin, returned, err := linkDirection(plan, via.Direction)
	if err != nil {
		return result, err
	}
	if returned.Definition.ID != target.Definition.ID || returned.ETag != target.ETag {
		return result, problem(422, "invalid_link_endpoint", "查询模型必须是当前方向的返回端对象模型")
	}
	originDecision, err := h.authorize(ctx, p, "instance.read", origin.Definition.ID)
	if err != nil {
		return result, err
	}
	bound := linkBoundDecision(targetDecision, originDecision, linkDecision, plan, current)
	var fingerprint string
	var lastValue json.RawMessage
	err = h.readLinkFactTx(ctx, p, plan, current, func(tx *sql.Tx) error {
		if current.Definition.Link.StorageBinding.Mode == "managed" {
			if !uuidPattern.MatchString(via.InstanceID) {
				return problem(422, "invalid_link_query", "平台对象实例标识必须为UUID")
			}
			if err := plan.checkReadAnchor(ctx, tx, p, origin.Definition, via.InstanceID, originDecision); err != nil {
				return err
			}
			predicate, err := managedLinkPredicate(ctx, plan, via.Direction, via.InstanceID, originDecision, nil)
			if err != nil {
				return err
			}
			compiled, err := compileManagedQuery(target.Definition, target.ETag, p, bound, query, h.cfg.CursorSecret, &predicate, plan.postgres)
			if err != nil {
				return err
			}
			fingerprint = compiled.Fingerprint
			result, lastValue, err = readLocalProjection(ctx, tx, compiled, target.Definition.ID, plan.postgres)
			if err != nil {
				return err
			}
		} else {
			originTables, returnedTables := plan.sourceTables, plan.targetTables
			if via.Direction == "in" {
				originTables, returnedTables = returnedTables, originTables
			}
			if plan.crossSource() && mappedKeyProperty(originTables[0]).DataType == "uuid" && !canonicalLinkUUID(via.InstanceID) {
				return problem(422, "invalid_source_key", "UUID 起点须使用规范小写表示")
			}
			anchorQuery := c.QuerySpec{Page: c.Page{Limit: 1}}
			anchor, err := compileMappedQuery(origin.Definition, originTables, origin.ETag, p, originDecision, anchorQuery, h.cfg.CursorSecret, via.InstanceID)
			if err != nil {
				return err
			}
			var id any
			if err = originTables[0].db.QueryRowContext(ctx, anchor.SQL, anchor.Args...).Scan(&id); errors.Is(err, sql.ErrNoRows) {
				return problem(404, "not_found", "起点实例不存在或不可访问")
			} else if err != nil {
				return err
			}
			var predicate sqlPredicate
			if plan.crossSource() {
				var keys []any
				predicate, keys, err = crossSourceLinkPredicate(ctx, p.TenantID, plan, via, originTables[0], returnedTables[0])
				bound.State = digest([]any{bound.State, keys})
			} else {
				predicate, err = externalLinkPredicate(plan, via.Direction, via.InstanceID, originDecision, nil)
			}
			if err != nil {
				return err
			}
			if err := prepareMappedWriteProjection(ctx, returnedTables, target); err != nil {
				return err
			}
			compiled, err := compileMappedQueryPredicate(target.Definition, returnedTables, target.ETag, p, bound, query, h.cfg.CursorSecret, "", &predicate)
			if err != nil {
				return err
			}
			fingerprint = compiled.Fingerprint
			result, lastValue, err = readMappedProjection(ctx, returnedTables, compiled, target.Definition.ID)
			if err != nil {
				return err
			}
		}
		if err := h.recheckLink(ctx, p, "link.query", current.Definition.ID, linkDecision); err != nil {
			return err
		}
		if err := h.recheck(ctx, p, "instance.read", origin.Definition.ID, originDecision); err != nil {
			return err
		}
		if err := h.recheck(ctx, p, "instance.query", target.Definition.ID, targetDecision); err != nil {
			return err
		}
		if err := h.recheckEnums(ctx, origin); err != nil {
			return err
		}
		if plan.crossSource() {
			if err := h.recheckCrossSourceLink(ctx, p.TenantID, plan); err != nil {
				return err
			}
		}
		return h.recheckEnums(ctx, target)
	})
	if err != nil {
		return result, err
	}
	if result.HasMore && len(result.Data) > 0 {
		result.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{Fingerprint: fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: target.Definition.ID, Digest: target.ETag, Authorization: digest(bound), LastID: result.Data[len(result.Data)-1].ID, LastValue: lastValue, Expires: time.Now().Add(time.Hour).Unix()})
	}
	return result, err
}

func (plan *linkPlan) checkReadAnchor(ctx context.Context, tx *sql.Tx, p c.Principal, origin c.Definition, id string, decision c.Decision) error {
	fields := storedProperties(origin.Schema.Properties)
	_, err := selectManagedFields(ctx, tx, origin, fields, p.TenantID, id, decision.RowFilter, false, plan.postgres)
	return err
}

func readLocalProjection(ctx context.Context, tx *sql.Tx, compiled compiledQuery, schemaID string, postgres bool) (c.QueryResult, json.RawMessage, error) {
	result := c.QueryResult{Data: []c.Instance{}, Fields: compiled.Projection}
	budget, err := newQueryBudget(safeQueryProperties(compiled.Projection))
	if err != nil {
		return result, nil, err
	}
	var lastValue json.RawMessage
	rows, err := tx.QueryContext(ctx, compiled.SQL, compiled.Args...)
	if err != nil {
		return result, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		values := make([]any, len(compiled.ScanFields)+2)
		dest := make([]any, len(values))
		for i := range values {
			dest[i] = &values[i]
		}
		if err = rows.Scan(dest...); err != nil {
			return result, nil, err
		}
		if len(result.Data) == compiled.Limit {
			result.HasMore = true
			break
		}
		if err = budget.checkDatabaseRow(values); err != nil {
			return result, nil, err
		}
		item := c.Instance{ID: dbString(values[0]), ETag: dbString(values[1]), SchemaID: schemaID, Values: map[string]json.RawMessage{}}
		for i, property := range compiled.ScanFields {
			raw, err := managedReadValue(property, values[i+2], postgres)
			if err != nil {
				return result, nil, err
			}
			if compiled.Sort != nil && compiled.Sort.ID == property.ID {
				lastValue = raw
			}
			for _, selected := range compiled.Projection {
				if selected.ID == property.ID {
					item.Values[property.ID] = raw
					break
				}
			}
		}
		if err = budget.add(item); err != nil {
			return result, nil, err
		}
		result.Data = append(result.Data, item)
	}
	if err = rows.Err(); err != nil {
		return result, nil, err
	}
	if err = rows.Close(); err != nil {
		return result, nil, err
	}
	return result, lastValue, nil
}

func (h *handler) createLinkInstance(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var request c.LinkWriteRequest
	if err = decode(w, r, &request); err != nil {
		writeError(w, err)
		return
	}
	if !uuidPattern.MatchString(request.SourceID) || !uuidPattern.MatchString(request.TargetID) {
		writeError(w, problem(422, "invalid_link_instance", "关系两端必须为有效平台实例标识"))
		return
	}
	contextID := request.ContextID
	current, err := h.currentScopedLink(r.Context(), p, r.PathValue("linkId"), contextID)
	if err != nil {
		writeError(w, err)
		return
	}
	decision, err := h.authorizeLink(r.Context(), p, "link.create", current.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if current.Definition.Link.StorageBinding.Mode != "managed" {
		writeError(w, problem(422, "mapped_link_writes_unsupported", "外部关系映射只开放查询，不能通过平台修改来源关系"))
		return
	}
	request.ValidFrom, request.ValidTo, err = c.NormalizeLinkValidity(current.Definition.Link.Temporal, request.ValidFrom, request.ValidTo)
	if err != nil {
		writeError(w, problem(422, "invalid_link_validity", err.Error()))
		return
	}
	plan, err := h.scopedLinkPlan(r.Context(), p, current, contextID)
	if err != nil {
		writeError(w, err)
		return
	}
	defer plan.close()
	sourceDecision, err := h.authorize(r.Context(), p, "instance.read", plan.source.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	targetDecision, err := h.authorize(r.Context(), p, "instance.read", plan.target.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := validateCreateEdgeValues(current.Definition.Link, decision, request.Values); err != nil {
		writeError(w, err)
		return
	}
	out := c.LinkInstance{ValidFrom: request.ValidFrom, ValidTo: request.ValidTo, Values: request.Values, ID: c.NewID(), LinkID: current.Definition.ID, SourceID: request.SourceID, TargetID: request.TargetID, ContextID: contextID, ETag: c.NewID()}
	err = h.linkFactTx(r.Context(), p, plan, current, func(tx *sql.Tx) error {
		if _, err := selectManagedInstance(r.Context(), tx, plan.source.Definition, p.TenantID, request.SourceID, sourceDecision.RowFilter, true, plan.postgres); err != nil {
			return err
		}
		if _, err := selectManagedInstance(r.Context(), tx, plan.target.Definition, p.TenantID, request.TargetID, targetDecision.RowFilter, true, plan.postgres); err != nil {
			return err
		}
		if err := checkPlatformTopology(r.Context(), tx, current.Definition, contextID, &topologyEdge{request.SourceID, request.TargetID}, true, plan.postgres); err != nil {
			return err
		}
		if err := checkPlatformTemporalEdge(r.Context(), tx, p, current.Definition.Link, out, plan.postgres); err != nil {
			return err
		}
		if err := claimComposition(r.Context(), tx, current.Definition, out); err != nil {
			return err
		}
		if err := insertPlatformEdge(r.Context(), tx, p, out, current.Definition.Link.Ordered, 0, plan.postgres); err != nil {
			return err
		}
		if err := emitLink(mutationContext(r), tx, p, plan, "link.created", out); err != nil {
			return err
		}
		if err := h.recheckLink(r.Context(), p, "link.create", current.Definition.ID, decision); err != nil {
			return err
		}
		if err := h.recheck(r.Context(), p, "instance.read", plan.source.Definition.ID, sourceDecision); err != nil {
			return err
		}
		return h.recheck(r.Context(), p, "instance.read", plan.target.Definition.ID, targetDecision)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", `"`+out.ETag+`"`)
	writeJSON(w, 201, out)
}

func validateCreateEdgeValues(link *c.Link, decision c.Decision, values map[string]json.RawMessage) error {
	for id := range values {
		if !edgeFieldAllowed(decision.WriteFields, id) {
			return problem(403, "forbidden_field", "无权写入关系属性")
		}
	}
	return validateEdgeValues(link, values)
}

func validateEdgeValues(link *c.Link, values map[string]json.RawMessage) error {
	fields := make(map[string]c.Property, len(link.Properties))
	for _, f := range link.Properties {
		fields[f.ID] = c.Property{ID: f.ID, Name: f.Name, DataType: f.DataType, Precision: 38, Scale: 12}
	}
	for id, value := range values {
		field, ok := fields[id]
		if !ok {
			return problem(422, "unknown_field", "关系属性标识无效")
		}
		if _, err := typedValue(field, value); err != nil {
			return err
		}
	}
	return nil
}

func (h *handler) changeLinkInstance(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	header := r.Header.Get("If-Match")
	etag := bareETag(header)
	if len(header) != 38 || header != `"`+etag+`"` || !uuidPattern.MatchString(etag) {
		writeError(w, problem(428, "precondition_required", "删除关系需要读取时返回的If-Match"))
		return
	}
	contextID := r.URL.Query().Get("contextId")
	current, err := h.currentScopedLink(r.Context(), p, r.PathValue("linkId"), contextID)
	if err != nil {
		writeError(w, err)
		return
	}
	decision, err := h.authorizeLink(r.Context(), p, "link.delete", current.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if current.Definition.Link.StorageBinding.Mode != "managed" {
		writeError(w, problem(422, "mapped_link_writes_unsupported", "外部关系映射只开放查询"))
		return
	}
	if !uuidPattern.MatchString(r.PathValue("edgeId")) {
		writeError(w, problem(404, "not_found", "关系实例不存在或不可访问"))
		return
	}
	var updated c.LinkInstance
	var createDecision, readDecision c.Decision
	replace := r.Method == http.MethodPut
	if replace {
		readDecision, err = h.authorizeLink(r.Context(), p, "link.query", current.Definition.ID)
		if err != nil {
			writeError(w, err)
			return
		}
		createDecision, err = h.authorizeLink(r.Context(), p, "link.create", current.Definition.ID)
		if err != nil {
			writeError(w, err)
			return
		}
		var body struct {
			Values map[string]json.RawMessage `json:"values"`
		}
		if err := decode(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if body.Values == nil || len(current.Definition.Link.Properties) == 0 {
			writeError(w, problem(422, "invalid_link_values", "需要已定义的关系属性与完整 values 对象"))
			return
		}
		if err := validateEdgeValues(current.Definition.Link, body.Values); err != nil {
			writeError(w, err)
			return
		}
		for id := range body.Values {
			if !edgeFieldAllowed(readDecision.ReadFields, id) {
				writeError(w, problem(403, "forbidden_field", "无权访问关系属性"))
				return
			}
		}

		updated.Values = body.Values
	}
	plan, err := h.scopedLinkPlan(r.Context(), p, current, contextID)
	if err != nil {
		writeError(w, err)
		return
	}
	defer plan.close()
	sourceDecision, err := h.authorize(r.Context(), p, "instance.read", plan.source.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	targetDecision, err := h.authorize(r.Context(), p, "instance.read", plan.target.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	err = h.linkFactTx(r.Context(), p, plan, current, func(tx *sql.Tx) error {
		out, err := lockedPlatformEdge(r.Context(), tx, p, current.Definition.ID, r.PathValue("edgeId"), contextID, plan.postgres)
		if err != nil {
			return err
		}
		if current.Definition.Link.Temporal {
			if err = readPlatformEdgeValidity(r.Context(), tx, p, &out, false, plan.postgres); err != nil {
				return err
			}
		}
		if _, err := selectManagedInstance(r.Context(), tx, plan.source.Definition, p.TenantID, out.SourceID, sourceDecision.RowFilter, true, plan.postgres); err != nil {
			return err
		}
		if _, err := selectManagedInstance(r.Context(), tx, plan.target.Definition, p.TenantID, out.TargetID, targetDecision.RowFilter, true, plan.postgres); err != nil {
			return err
		}
		if out.ETag != etag {
			return problem(412, "precondition_failed", "关系实例已改变，请重新读取")
		}
		if replace {
			out.Values, err = replaceEdgeValues(r.Context(), tx, p, out, current.Definition.Link, readDecision.ReadFields, createDecision.WriteFields, updated.Values, plan.postgres)
			if err != nil {
				return err
			}
			out.ETag = c.NewID()
			payload, err := json.Marshal(out.Values)
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(r.Context(), managedSQL("UPDATE "+quote(linkTableName(out.LinkID))+" SET edge_values=?,etag=? WHERE tenant_id=? AND id=? AND etag=?", plan.postgres), string(payload), out.ETag, p.TenantID, out.ID, etag)
			if err != nil {
				return err
			}
			if err = mutationAffected(result); err != nil {
				return err
			}
			if err := emitLink(mutationContext(r), tx, p, plan, "link.updated", out); err != nil {
				return err
			}
			if err := h.recheckLink(r.Context(), p, "link.create", out.LinkID, createDecision); err != nil {
				return err
			}
			if err := h.recheckLink(r.Context(), p, "link.query", out.LinkID, readDecision); err != nil {
				return err
			}
			filterEdgeValues(out.Values, readDecision.ReadFields)
			updated = out
		} else {
			if current.Definition.Link.Composition {
				if err := preventOrphan(r.Context(), tx, p.TenantID, current.Definition.Link.TargetSchemaID); err != nil {
					return err
				}
			}
			if err := releaseComposition(r.Context(), tx, current.Definition, out); err != nil {
				return err
			}
			result, err := tx.ExecContext(r.Context(), managedSQL("DELETE FROM "+quote(linkTableName(current.Definition.ID))+" WHERE tenant_id=? AND id=? AND etag=?", plan.postgres), p.TenantID, out.ID, etag)
			if err != nil {
				return err
			}
			if err = mutationAffected(result); err != nil {
				return err
			}
			if err := emitLink(mutationContext(r), tx, p, plan, "link.deleted", out); err != nil {
				return err
			}
		}
		if err := h.recheckLink(r.Context(), p, "link.delete", current.Definition.ID, decision); err != nil {
			return err
		}
		if err := h.recheck(r.Context(), p, "instance.read", plan.source.Definition.ID, sourceDecision); err != nil {
			return err
		}
		return h.recheck(r.Context(), p, "instance.read", plan.target.Definition.ID, targetDecision)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if replace {
		w.Header().Set("ETag", `"`+updated.ETag+`"`)
		writeJSON(w, 200, updated)
		return
	}
	w.WriteHeader(204)
}

func emitLink(ctx context.Context, tx *sql.Tx, p c.Principal, plan *linkPlan, event string, instance c.LinkInstance) error {
	instance.Values = nil // Outbox events carry edge identity only.
	payload, _ := json.Marshal(instance)
	_, err := tx.ExecContext(ctx, managedSQL("INSERT INTO af_data_outbox (id,tenant_id,schema_id,entity_id,event_type,payload) VALUES (?,?,?,?,?,?)", plan.postgres), c.NewID(), p.TenantID, instance.LinkID, instance.ID, event, string(payload))
	if err != nil {
		return err
	}
	if event != "link.created" && event != "link.deleted" {
		return nil
	}
	kind := c.LifecycleLinkCreated
	if event == "link.deleted" {
		kind = c.LifecycleLinkDeleted
	}
	if err := emitLifecycleMutation(ctx, tx, p, plan.source, instance.SourceID, kind, instance.LinkID); err != nil {
		return err
	}
	if plan.target.Definition.ID == plan.source.Definition.ID && instance.TargetID == instance.SourceID {
		return nil
	}
	return emitLifecycleMutation(ctx, tx, p, plan.target, instance.TargetID, kind, instance.LinkID)
}

func (h *handler) listLinkInstances(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	parameters := r.URL.Query()
	for key, values := range parameters {
		if (key != "direction" && key != "instanceId" && key != "limit" && key != "cursor" && key != "contextId" && key != "asOf" && key != "allIntervals") || len(values) != 1 {
			writeError(w, problem(422, "invalid_link_query", "关系列表包含未知或重复参数"))
			return
		}
	}
	direction, anchor := parameters.Get("direction"), parameters.Get("instanceId")
	limit, err := strconv.Atoi(parameters.Get("limit"))
	if err != nil || limit < 1 || limit > 100 || !uuidPattern.MatchString(anchor) {
		writeError(w, problem(422, "invalid_link_query", "关系列表需要实例标识与1到100的分页大小"))
		return
	}
	contextID := parameters.Get("contextId")
	current, err := h.currentScopedLink(r.Context(), p, r.PathValue("linkId"), contextID)
	if err != nil {
		writeError(w, err)
		return
	}
	decision, err := h.authorizeLink(r.Context(), p, "link.query", current.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if current.Definition.Link.StorageBinding.Mode != "managed" {
		writeError(w, problem(422, "mapped_link_instances_unsupported", "外部关系只提供对象导航查询，不提供平台关系实例列表"))
		return
	}
	requestedAsOf := parameters.Get("asOf")
	allIntervals := parameters.Get("allIntervals") == "true"
	if parameters.Has("allIntervals") && !allIntervals || allIntervals && requestedAsOf != "" || !current.Definition.Link.Temporal && (parameters.Has("asOf") || allIntervals) {
		writeError(w, problem(422, "invalid_link_time", "有效时间参数只用于时间型关系，全部区间与指定时点不能同时使用"))
		return
	}
	if requestedAsOf != "" {
		requestedAsOf, err = c.NormalizeTemporalTime(requestedAsOf)
		if err != nil {
			writeError(w, problem(422, "invalid_link_time", err.Error()))
			return
		}
	}
	asOf := requestedAsOf
	if current.Definition.Link.Temporal && !allIntervals && asOf == "" {
		asOf = time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	}
	plan, err := h.scopedLinkPlan(r.Context(), p, current, contextID)
	if err != nil {
		writeError(w, err)
		return
	}
	defer plan.close()
	origin, target, err := linkDirection(plan, direction)
	if err != nil {
		writeError(w, err)
		return
	}
	originDecision, err := h.authorize(r.Context(), p, "instance.read", origin.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	targetDecision, err := h.authorize(r.Context(), p, "instance.query", target.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	bound := linkBoundDecision(targetDecision, originDecision, decision, plan, current)
	fingerprint := digest(struct {
		Direction, Anchor, AsOf string
		Limit                   int
		AllIntervals            bool
	}{direction, anchor, requestedAsOf, limit, allIntervals})
	lastID := ""
	if token := parameters.Get("cursor"); token != "" {
		cursor, e := parseCursor(h.cfg.CursorSecret, token)
		if e != nil {
			writeError(w, e)
			return
		}
		if cursor.TenantID != p.TenantID || cursor.Subject != p.Subject || cursor.SchemaID != current.Definition.ID || cursor.Digest != current.ETag || cursor.Authorization != digest(bound) || cursor.Fingerprint != fingerprint {
			writeError(w, problem(422, "invalid_cursor", "关系定义、查询或权限已改变"))
			return
		}
		lastID = cursor.LastID
		if current.Definition.Link.Temporal && !allIntervals {
			if cursor.AsOf == "" || requestedAsOf != "" && requestedAsOf != cursor.AsOf {
				writeError(w, problem(422, "invalid_cursor", "关系时间游标已失效"))
				return
			}
			asOf = cursor.AsOf
		}
	}
	readableFields := make([]string, 0, len(current.Definition.Link.Properties))
	for _, field := range current.Definition.Link.Properties {
		if edgeFieldAllowed(decision.ReadFields, field.ID) {
			readableFields = append(readableFields, field.ID)
		}
	}
	out := struct {
		AsOf           string           `json:"asOf,omitempty"`
		ReadableFields []string         `json:"readableFields"`
		Data           []c.LinkInstance `json:"data"`
		NextCursor     string           `json:"nextCursor,omitempty"`
		HasMore        bool             `json:"hasMore"`
	}{AsOf: asOf, Data: []c.LinkInstance{}, ReadableFields: readableFields}
	err = h.readLinkFactTx(r.Context(), p, plan, current, func(tx *sql.Tx) error {
		if err := plan.checkReadAnchor(r.Context(), tx, p, origin.Definition, anchor, originDecision); err != nil {
			return err
		}
		fromCol, toCol := "source_id", "target_id"
		if direction == "in" {
			fromCol, toCol = toCol, fromCol
		}
		originCompiler := expressionCompiler{schema: origin.Definition.Schema, allowed: []string{"*"}, column: func(property c.Property) (string, error) {
			return "`af_link_origin`." + quote(columnName(property.ID)), nil
		}}
		targetCompiler := expressionCompiler{schema: target.Definition.Schema, allowed: []string{"*"}, column: func(property c.Property) (string, error) {
			return "`af_link_target`." + quote(columnName(property.ID)), nil
		}}
		originSQL, originArgs, err := originCompiler.compile(originDecision.RowFilter, 0)
		if err != nil {
			return err
		}
		targetSQL, targetArgs, err := targetCompiler.compile(targetDecision.RowFilter, 0)
		if err != nil {
			return err
		}
		projection := "e.id,e.source_id,e.target_id,e.etag"
		if current.Definition.Link.Temporal {
			projection += ",e.valid_from,e.valid_to"
		}
		withValues := len(current.Definition.Link.Properties) > 0
		if withValues {
			projection += ",e.edge_values"
		}
		statement := "SELECT " + projection + " FROM " + quote(linkTableName(current.Definition.ID)) + " AS e JOIN " + quote(tableName(origin.Definition.ID)) + " AS `af_link_origin` ON `af_link_origin`.tenant_id=e.tenant_id AND `af_link_origin`.id=e." + quote(fromCol) + " JOIN " + quote(tableName(target.Definition.ID)) + " AS `af_link_target` ON `af_link_target`.tenant_id=e.tenant_id AND `af_link_target`.id=e." + quote(toCol) + " WHERE e.tenant_id=? AND e." + quote(fromCol) + "=? AND (" + originSQL + ") AND (" + targetSQL + ")"
		args := append([]any{p.TenantID, anchor}, originArgs...)
		args = append(args, targetArgs...)
		if asOf != "" {
			condition, values := temporalLinkPredicate(current.Definition.Link, "e", asOf)
			statement += " AND " + condition
			args = append(args, values...)
		}
		if contextID != "" {
			statement += " AND e.context_id=?"
			args = append(args, contextID)
		}
		if lastID != "" {
			statement += " AND e.id>?"
			args = append(args, lastID)
		}
		statement += " ORDER BY e.id ASC LIMIT ?"
		args = append(args, limit+1)
		rows, err := tx.QueryContext(r.Context(), managedSQL(statement, plan.postgres), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			edge := c.LinkInstance{LinkID: current.Definition.ID, ContextID: contextID}
			var payload []byte
			dest := []any{&edge.ID, &edge.SourceID, &edge.TargetID, &edge.ETag}
			var start time.Time
			var end sql.NullTime
			if current.Definition.Link.Temporal {
				dest = append(dest, &start, &end)
			}
			if withValues {
				dest = append(dest, &payload)
			}
			if err = rows.Scan(dest...); err != nil {
				rows.Close()
				return err
			}
			if len(out.Data) == limit {
				out.HasMore = true
				break
			}
			if current.Definition.Link.Temporal {
				const layout = "2006-01-02T15:04:05.000000Z"
				edge.ValidFrom = start.UTC().Format(layout)
				if end.Valid {
					edge.ValidTo = end.Time.UTC().Format(layout)
				}
			}
			if len(payload) > 0 {
				if err = json.Unmarshal(payload, &edge.Values); err != nil {
					rows.Close()
					return err
				}
				if err = validateEdgeValues(current.Definition.Link, edge.Values); err != nil {
					rows.Close()
					return err
				}
			}
			filterEdgeValues(edge.Values, decision.ReadFields)
			out.Data = append(out.Data, edge)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if err = h.recheckLink(r.Context(), p, "link.query", current.Definition.ID, decision); err != nil {
			return err
		}
		if err = h.recheck(r.Context(), p, "instance.read", origin.Definition.ID, originDecision); err != nil {
			return err
		}
		return h.recheck(r.Context(), p, "instance.query", target.Definition.ID, targetDecision)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if out.HasMore && len(out.Data) > 0 {
		out.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{AsOf: asOf, Fingerprint: fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: current.Definition.ID, Digest: current.ETag, Authorization: digest(bound), LastID: out.Data[len(out.Data)-1].ID, Expires: time.Now().Add(time.Hour).Unix()})
		if err != nil {
			writeError(w, err)
			return
		}
	}
	writeJSON(w, 200, out)
}
