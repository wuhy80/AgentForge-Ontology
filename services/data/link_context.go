package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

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
	if link.Cardinality == "1:1" || link.Cardinality == "N:1" {
		indexes = append(indexes, edgeIndex{"edge_source", scope("source_id"), true})
	}
	if link.Cardinality == "1:1" || link.Cardinality == "1:N" {
		indexes = append(indexes, edgeIndex{"edge_target", scope("target_id"), true})
	}
	if link.ContextSchemaID != "" {
		indexes = append(indexes, edgeIndex{"edge_source_fk", []string{"tenant_id", "source_id"}, false}, edgeIndex{"edge_target_fk", []string{"tenant_id", "target_id"}, false})
	}
	return indexes
}

func (h *handler) scopedLinkPlan(ctx context.Context, p c.Principal, current c.CurrentDefinition, contextID string) (*linkPlan, error) {
	plan, err := h.planLink(ctx, current.Definition)
	if err != nil {
		return nil, err
	}
	if plan.contextModel != nil {
		if !uuidPattern.MatchString(contextID) {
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
	_, err := selectInstanceFields(ctx, tx, plan.contextModel.Definition, nil, p.TenantID, plan.contextID, plan.contextDecision.RowFilter, true)
	return err
}

func (h *handler) recheckLinkContext(ctx context.Context, p c.Principal, plan *linkPlan) error {
	if plan.contextModel == nil {
		return nil
	}
	return h.recheck(ctx, p, "instance.read", plan.contextModel.Definition.ID, plan.contextDecision)
}

func (h *handler) linkFactTx(ctx context.Context, p c.Principal, plan *linkPlan, current c.CurrentDefinition, apply func(*sql.Tx) error) error {
	return h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.linkGates(ctx, tx, p, plan, &current); err != nil {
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

func insertManagedEdge(ctx context.Context, tx *sql.Tx, p c.Principal, edge c.LinkInstance) error {
	fields, marks := "tenant_id,id,source_id,target_id,etag", "?,?,?,?,?"
	args := []any{p.TenantID, edge.ID, edge.SourceID, edge.TargetID, edge.ETag}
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
	_, err := tx.ExecContext(ctx, "INSERT INTO "+quote(linkTableName(edge.LinkID))+" ("+fields+") VALUES ("+marks+")", args...)
	return err
}

func lockedManagedEdge(ctx context.Context, tx *sql.Tx, p c.Principal, linkID, edgeID, contextID string) (c.LinkInstance, error) {
	out := c.LinkInstance{LinkID: linkID, ContextID: contextID}
	statement := "SELECT id,source_id,target_id,etag FROM " + quote(linkTableName(linkID)) + " WHERE tenant_id=? AND id=?"
	args := []any{p.TenantID, edgeID}
	if contextID != "" {
		statement += " AND context_id=?"
		args = append(args, contextID)
	}
	err := tx.QueryRowContext(ctx, statement+" FOR UPDATE", args...).Scan(&out.ID, &out.SourceID, &out.TargetID, &out.ETag)
	if errors.Is(err, sql.ErrNoRows) {
		err = problem(404, "not_found", "关系实例不存在或不可访问")
	}
	return out, err
}

func checkTransactionContexts(ctx context.Context, tx *sql.Tx, p c.Principal, links []preparedTransactionLink) error {
	for _, link := range links {
		if err := link.plan.checkContextRow(ctx, tx, p); err != nil {
			return err
		}
	}
	return nil
}
