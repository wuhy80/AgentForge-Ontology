package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type edgeIndex struct {
	name    string
	columns []string
	unique  bool
}

func managedEdgeIndexes(link *c.Link) []edgeIndex {
	scope := func(cols ...string) []string {
		keys := []string{"tenant_id"}
		if link.ContextSchemaID != "" {
			keys = append(keys, "context_id")
		}
		return append(keys, cols...)
	}
	indexes := []edgeIndex{{"PRIMARY", []string{"tenant_id", "id"}, true}, {"edge_pair", scope("source_id", "target_id"), true}, {"edge_reverse", scope("target_id", "source_id"), false}}
	if link.Temporal {
		indexes = []edgeIndex{{"PRIMARY", []string{"tenant_id", "id"}, true}, {"edge_pair", scope("source_id", "target_id", "valid_from", "id"), false}, {"edge_reverse", scope("target_id", "source_id", "valid_from", "id"), false}}
		if link.Cardinality == "1:1" || link.Cardinality == "N:1" {
			indexes = append(indexes, edgeIndex{"edge_source", scope("source_id", "valid_from", "id"), false})
		}
		if link.Cardinality == "1:1" || link.Cardinality == "1:N" {
			indexes = append(indexes, edgeIndex{"edge_target", scope("target_id", "valid_from", "id"), false})
		}
		return indexes
	}
	if link.Cardinality == "1:1" || link.Cardinality == "N:1" {
		indexes = append(indexes, edgeIndex{"edge_source", scope("source_id"), true})
	}
	if link.Cardinality == "1:1" || link.Cardinality == "1:N" {
		indexes = append(indexes, edgeIndex{"edge_target", scope("target_id"), true})
	}
	if link.Ordered {
		indexes = append(indexes, edgeIndex{"edge_order", []string{"tenant_id", "source_id", "order_key"}, true})
	}
	if link.ContextSchemaID != "" {
		indexes = append(indexes, edgeIndex{"edge_source_fk", []string{"tenant_id", "source_id"}, false}, edgeIndex{"edge_target_fk", []string{"tenant_id", "target_id"}, false})
	}
	return indexes
}

func (h *handler) scopedLinkPlan(ctx context.Context, p c.Principal, current c.CurrentDefinition, contextID string) (*linkPlan, error) {
	return h.linkPlanWithScope(ctx, p, current, contextID, nil)
}

func (h *handler) linkPlanWithScope(ctx context.Context, p c.Principal, current c.CurrentDefinition, contextID string, ref *c.TransactionResultReference) (*linkPlan, error) {
	plan, err := h.planLink(ctx, current.Definition)
	if err != nil {
		return nil, err
	}
	if ref != nil && (plan.contextModel == nil || contextID != "") {
		plan.close()
		return nil, problem(422, "invalid_link_context", "上下文引用与关系不符")
	}
	if plan.contextModel != nil {
		if ref == nil && !uuidPattern.MatchString(contextID) {
			plan.close()
			return nil, problem(422, "invalid_link_context", "此关系需要上下文实例")
		}
		plan.contextDecision, err = h.authorize(ctx, p, "instance.read", plan.contextModel.Definition.ID)
		if err != nil {
			plan.close()
			return nil, err
		}
		plan.contextID = contextID
	}
	return plan, nil
}

func (plan *linkPlan) checkContextRow(ctx context.Context, tx *sql.Tx, p c.Principal) error {
	if plan.contextModel == nil {
		return nil
	}
	_, err := selectManagedFields(ctx, tx, plan.contextModel.Definition, nil, p.TenantID, plan.contextID, plan.contextDecision.RowFilter, true, plan.postgres)
	return err
}

func (h *handler) recheckLinkContext(ctx context.Context, p c.Principal, plan *linkPlan) error {
	if plan.contextModel == nil {
		return nil
	}
	return h.recheck(ctx, p, "instance.read", plan.contextModel.Definition.ID, plan.contextDecision)
}

func (h *handler) linkFactTx(ctx context.Context, p c.Principal, plan *linkPlan, current c.CurrentDefinition, apply func(*sql.Tx) error) error {
	if plan.postgres {
		for _, endpoint := range []c.CurrentDefinition{plan.source, plan.target} {
			if err := validatePostgresMutation(endpoint.Definition); err != nil {
				return err
			}
		}
	}
	err := h.withLinkGates(ctx, p, plan, current, false, apply)
	if plan.postgres && err != nil {
		if postgresErrorCode(err) == "23503" {
			return problem(409, "link_endpoint_conflict", "关系端点已改变或不存在，请重新读取")
		}
		return platformWriteError(err)
	}
	return err
}

func (h *handler) readLinkFactTx(ctx context.Context, p c.Principal, plan *linkPlan, current c.CurrentDefinition, apply func(*sql.Tx) error) error {
	return h.withLinkGates(ctx, p, plan, current, true, apply)
}

func (h *handler) withLinkGates(ctx context.Context, p c.Principal, plan *linkPlan, current c.CurrentDefinition, readOnly bool, apply func(*sql.Tx) error) error {
	return h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.lockLinkGates(ctx, tx, p, plan, &current, readOnly); err != nil {
			return err
		}
		if err := plan.checkContextRow(ctx, tx, p); err != nil {
			return err
		}
		if err := apply(tx); err != nil {
			return err
		}
		return h.recheckLinkContext(ctx, p, plan)
	})
}

func insertManagedEdge(ctx context.Context, tx *sql.Tx, p c.Principal, edge c.LinkInstance, ordered bool, position int64) error {
	return insertPlatformEdge(ctx, tx, p, edge, ordered, position, false)
}

func insertPlatformEdge(ctx context.Context, tx *sql.Tx, p c.Principal, edge c.LinkInstance, ordered bool, position int64, postgres bool) error {
	fields, marks := "tenant_id,id,source_id,target_id,etag", "?,?,?,?,?"
	args := []any{p.TenantID, edge.ID, edge.SourceID, edge.TargetID, edge.ETag}
	if edge.ValidFrom != "" {
		fields += ",valid_from,valid_to"
		marks += ",?,?"
		args = append(args, temporalSQLTime(edge.ValidFrom), temporalSQLEnd(edge.ValidTo))
	}
	if ordered {
		if position == 0 {
			rows, err := tx.QueryContext(ctx, managedSQL("SELECT order_key FROM "+quote(linkTableName(edge.LinkID))+" WHERE tenant_id=? AND source_id=? ORDER BY order_key DESC LIMIT ? FOR UPDATE", postgres), p.TenantID, edge.SourceID, c.MaxOrderedLinkMembers+1)
			if err != nil {
				return err
			}
			count, last := 0, int64(0)
			for rows.Next() {
				var key int64
				if err = rows.Scan(&key); err != nil {
					rows.Close()
					return err
				}
				if count == 0 {
					last = key
				}
				count++
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}

			if count >= c.MaxOrderedLinkMembers {
				return problem(422, "link_order_budget", "此顺序范围已达到成员预算")
			}
			if last < 0 || last > math.MaxInt64-orderStep {
				return problem(409, "link_order_rebalance_required", "顺序键需要通过顺序编辑重新分配")
			}
			position = last + orderStep
		}
		fields += ",order_key"
		marks += ",?"
		args = append(args, position)
	}
	if len(edge.Values) > 0 {
		data, err := json.Marshal(edge.Values)
		if err != nil {
			return err
		}
		fields += ",edge_values"
		marks += ",?"
		args = append(args, string(data))
	}
	if edge.ContextID != "" {
		fields += ",context_id"
		marks += ",?"
		args = append(args, edge.ContextID)
	}
	_, err := tx.ExecContext(ctx, managedSQL("INSERT INTO "+quote(linkTableName(edge.LinkID))+" ("+fields+") VALUES ("+marks+")", postgres), args...)
	return err
}

func lockedManagedEdge(ctx context.Context, tx *sql.Tx, p c.Principal, linkID, edgeID, contextID string) (c.LinkInstance, error) {
	return lockedPlatformEdge(ctx, tx, p, linkID, edgeID, contextID, false)
}

func lockedPlatformEdge(ctx context.Context, tx *sql.Tx, p c.Principal, linkID, edgeID, contextID string, postgres bool) (c.LinkInstance, error) {
	out := c.LinkInstance{LinkID: linkID, ContextID: contextID}
	statement := "SELECT id,source_id,target_id,etag FROM " + quote(linkTableName(linkID)) + " WHERE tenant_id=? AND id=?"
	args := []any{p.TenantID, edgeID}
	if contextID != "" {
		statement += " AND context_id=?"
		args = append(args, contextID)
	}
	err := tx.QueryRowContext(ctx, managedSQL(statement+" FOR UPDATE", postgres), args...).Scan(&out.ID, &out.SourceID, &out.TargetID, &out.ETag)
	if errors.Is(err, sql.ErrNoRows) {
		err = problem(404, "not_found", "关系实例不存在或不可访问")
	}
	return out, err
}

func checkTransactionContexts(ctx context.Context, tx *sql.Tx, p c.Principal, links []preparedTransactionLink) error {
	for _, link := range links {
		// New contexts do not exist yet. Resolve and check them from the
		// completed operations on both initial execution and receipt replay.
		if link.request.ContextRef != nil {
			continue
		}
		if err := link.plan.checkContextRow(ctx, tx, p); err != nil {
			return err
		}
	}
	return nil
}

func edgeFieldAllowed(fields []string, id string) bool {
	return fieldAllowed(fields, id)
}

func filterEdgeValues(values map[string]json.RawMessage, fields []string) {
	for id := range values {
		if !edgeFieldAllowed(fields, id) {
			delete(values, id)
		}
	}
}

// The caller has locked this tenant's edge, checked both endpoints and
// matched the edge ETag. Preserve fields outside the editable intersection.
func replaceEdgeValues(ctx context.Context, tx *sql.Tx, p c.Principal, edge c.LinkInstance, link *c.Link, read, write []string, input map[string]json.RawMessage, postgres bool) (map[string]json.RawMessage, error) {
	var payload []byte
	if err := tx.QueryRowContext(ctx, managedSQL("SELECT edge_values FROM "+quote(linkTableName(edge.LinkID))+" WHERE tenant_id=? AND id=?", postgres), p.TenantID, edge.ID).Scan(&payload); err != nil {
		return nil, err
	}
	existing := map[string]json.RawMessage{}
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &existing); err != nil {
			return nil, err
		}
		if existing == nil || validateEdgeValues(link, existing) != nil {
			return nil, problem(409, "source_drift", "关系属性与当前定义不一致")
		}
	}
	editable := false
	for _, field := range link.Properties {
		id := field.ID
		if !edgeFieldAllowed(read, id) {
			continue
		}
		value, supplied := input[id]
		if !edgeFieldAllowed(write, id) {
			if supplied {
				var before, after any
				if json.Unmarshal(existing[id], &before) != nil || json.Unmarshal(value, &after) != nil || before != after {
					return nil, problem(403, "forbidden_field", "无权修改该关系属性")
				}
			}
			continue
		}
		editable = true
		if supplied {
			existing[id] = value
		} else {
			delete(existing, id)
		}
	}
	if !editable {
		return nil, problem(403, "forbidden_field", "没有可编辑的关系属性")
	}
	return existing, nil
}
