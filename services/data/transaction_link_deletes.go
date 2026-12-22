package data

import (
	"context"
	"database/sql"
	"errors"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func transactionLinkAuthorization(link preparedTransactionLink) map[string]string {
	out := map[string]string{"link": digest(link.decision), "source": digest(link.sourceDecision), "target": digest(link.targetDecision)}
	if link.plan.contextModel != nil {
		out["context"] = digest(link.plan.contextDecision)
	}
	return out
}

// Deletes precede all object mutations and creates, so restrict FKs and 1:1
// uniqueness are satisfied without exposing an intermediate committed state.
func applyTransactionLinkDeletes(ctx context.Context, tx *sql.Tx, p c.Principal, links []preparedTransactionLink, saved *transactionSaved) ([]c.TransactionLinkResult, error) {
	results := []c.TransactionLinkResult{}
	for _, link := range links {
		if link.deletion == nil {
			continue
		}
		postgres := link.plan.postgres
		out, err := lockedPlatformEdge(ctx, tx, p, link.current.Definition.ID, link.deletion.ID, link.request.ContextID, postgres)
		if err != nil {
			return nil, err
		}
		if link.current.Definition.Link.Temporal {
			if err = readPlatformEdgeValidity(ctx, tx, p, &out, false, postgres); err != nil {
				return nil, err
			}
		}
		source, err := selectManagedInstance(ctx, tx, link.plan.source.Definition, p.TenantID, out.SourceID, link.sourceDecision.RowFilter, true, postgres)
		if err != nil {
			return nil, err
		}
		target, err := selectManagedInstance(ctx, tx, link.plan.target.Definition, p.TenantID, out.TargetID, link.targetDecision.RowFilter, true, postgres)
		if err != nil {
			return nil, err
		}
		if out.ETag != bareETag(link.deletion.IfMatch) {
			return nil, problem(412, "precondition_failed", "关系实例已改变，请重新读取")
		}
		if err = releaseComposition(ctx, tx, link.current.Definition, out, postgres); err != nil {
			return nil, err
		}
		remove := "DELETE FROM " + quote(linkTableName(out.LinkID)) + " WHERE tenant_id=? AND id=? AND etag=?"
		deleted, err := tx.ExecContext(ctx, managedSQL(remove, postgres), p.TenantID, out.ID, out.ETag)
		if err != nil {
			return nil, err
		}
		if err = mutationAffected(deleted); err != nil {
			return nil, err
		}
		if err = emitLink(ctx, tx, p, link.plan, "link.deleted", out); err != nil {
			return nil, err
		}
		result := c.TransactionLinkResult{ClientKey: link.request.ClientKey, Instance: out}
		saved.LinkDeletes = append(saved.LinkDeletes, transactionSavedLink{Result: result, Source: source, Target: target, Authorization: transactionLinkAuthorization(link)})
		budget := jsonBudget{remaining: c.MaxDataResponseBytes - 1}
		if err = budget.add(saved); err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, nil
}

func replayTransactionLinkDeletes(ctx context.Context, tx *sql.Tx, p c.Principal, links []preparedTransactionLink, saved transactionSaved) ([]c.TransactionLinkResult, error) {
	deletes := []preparedTransactionLink{}
	for _, link := range links {
		if link.deletion != nil {
			deletes = append(deletes, link)
		}
	}
	if len(deletes) != len(saved.LinkDeletes) {
		return nil, problem(500, "idempotency_corrupt", "无法核对原事务关系删除结果")
	}
	results := []c.TransactionLinkResult{}
	for i, link := range deletes {
		postgres := link.plan.postgres
		history := saved.LinkDeletes[i]
		out := history.Result.Instance
		if out.Values != nil {
			return nil, problem(500, "idempotency_corrupt", "事务关系删除回执不应含有属性值")
		}
		from, to, validityErr := c.NormalizeLinkValidity(link.current.Definition.Link.Temporal, out.ValidFrom, out.ValidTo)
		if validityErr != nil || from != out.ValidFrom || to != out.ValidTo {
			return nil, problem(500, "idempotency_corrupt", "无法核对原关系删除有效时间")
		}
		if out.ContextID != link.request.ContextID || out.ID != link.deletion.ID || out.ETag != bareETag(link.deletion.IfMatch) || out.LinkID != link.current.Definition.ID || history.Result.ClientKey != link.request.ClientKey || !uuidPattern.MatchString(out.SourceID) || !uuidPattern.MatchString(out.TargetID) || history.Source.ID != out.SourceID || history.Target.ID != out.TargetID || history.Source.SchemaID != link.plan.source.Definition.ID || history.Target.SchemaID != link.plan.target.Definition.ID {
			return nil, problem(500, "idempotency_corrupt", "无法核对原事务关系删除结果")
		}
		// As with object-delete receipts, a deleted row cannot be re-read. A
		// changed authorization digest must never disclose its historical ID.
		for name, value := range transactionLinkAuthorization(link) {
			if history.Authorization[name] != value {
				return nil, problem(409, "authorization_changed", "授权已改变，不能交付原关系删除回执")
			}
		}
		for _, endpoint := range []struct {
			current    c.CurrentDefinition
			decision   c.Decision
			historical c.Instance
		}{
			{link.plan.source, link.sourceDecision, history.Source}, {link.plan.target, link.targetDecision, history.Target},
		} {
			for _, property := range storedProperties(endpoint.current.Definition.Schema.Properties) {
				if _, exists := endpoint.historical.Values[property.ID]; !exists {
					return nil, problem(409, "definition_changed", "端点模型已改变，不能交付旧关系回执")
				}
			}
			if err := checkPlatformRow(ctx, tx, endpoint.current.Definition.Schema, endpoint.historical.Values, endpoint.decision.RowFilter, postgres); err != nil {
				return nil, err
			}
			// Only an absent endpoint may skip the current-row check. Applying
			// the filter in the lookup would also hide a now-forbidden row.
			actual, err := selectManagedInstance(ctx, tx, endpoint.current.Definition, p.TenantID, endpoint.historical.ID, nil, true, postgres)
			var api *apiError
			if errors.As(err, &api) && api.status == 404 {
				continue
			}
			if err != nil {
				return nil, err
			}
			if err = checkPlatformRow(ctx, tx, endpoint.current.Definition.Schema, actual.Values, endpoint.decision.RowFilter, postgres); err != nil {
				return nil, err
			}
		}
		var id string
		// A reappearing edge invalidates the receipt even in another context.
		lookup := "SELECT id FROM " + quote(linkTableName(out.LinkID)) + " WHERE tenant_id=? AND id=? FOR UPDATE"
		err := tx.QueryRowContext(ctx, managedSQL(lookup, postgres), p.TenantID, out.ID).Scan(&id)
		if err == nil {
			return nil, problem(409, "link_changed", "原删除关系重新出现，不能交付旧回执")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		results = append(results, history.Result)
	}
	return results, nil
}
