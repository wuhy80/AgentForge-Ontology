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

// NormalizeLinkValidity supplies UTC microseconds. Both platform connections
// use UTC, including when binding these values to PostgreSQL timestamptz.
func temporalSQLTime(value string) string {
	return strings.ReplaceAll(strings.TrimSuffix(value, "Z"), "T", " ")
}
func temporalSQLEnd(value string) any {
	if value == "" {
		return nil
	}
	return temporalSQLTime(value)
}

func checkTemporalEdge(ctx context.Context, tx *sql.Tx, p c.Principal, link *c.Link, edge c.LinkInstance) error {
	return checkPlatformTemporalEdge(ctx, tx, p, link, edge, false)
}

// Both endpoint rows must already be locked. Every authorized write follows
// the same lock protocol, including batches and historical interval changes.
func checkPlatformTemporalEdge(ctx context.Context, tx *sql.Tx, p c.Principal, link *c.Link, edge c.LinkInstance, postgres bool) error {
	if !link.Temporal {
		return nil
	}
	match := "(source_id=? AND target_id=?)"
	args := []any{p.TenantID, edge.SourceID, edge.TargetID}
	if link.Cardinality == "1:1" || link.Cardinality == "N:1" {
		match += " OR source_id=?"
		args = append(args, edge.SourceID)
	}
	if link.Cardinality == "1:1" || link.Cardinality == "1:N" {
		match += " OR target_id=?"
		args = append(args, edge.TargetID)
	}
	where := "tenant_id=? AND (" + match + ") AND (valid_to IS NULL OR valid_to>?)"
	args = append(args, temporalSQLTime(edge.ValidFrom))
	if edge.ValidTo != "" {
		where += " AND valid_from<?"
		args = append(args, temporalSQLTime(edge.ValidTo))
	}
	if edge.ID != "" {
		where += " AND id<>?"
		args = append(args, edge.ID)
	}
	var id string
	statement := "SELECT id FROM " + quote(linkTableName(edge.LinkID)) + " WHERE " + where + " LIMIT 1 FOR UPDATE"
	err := tx.QueryRowContext(ctx, managedSQL(statement, postgres), args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return problem(409, "link_interval_conflict", "关系有效区间与现有事实或基数约束冲突")
}

func readManagedEdgeValidity(ctx context.Context, tx *sql.Tx, p c.Principal, edge *c.LinkInstance, lock bool) error {
	return readPlatformEdgeValidity(ctx, tx, p, edge, lock, false)
}

func readPlatformEdgeValidity(ctx context.Context, tx *sql.Tx, p c.Principal, edge *c.LinkInstance, lock, postgres bool) error {
	statement := "SELECT valid_from,valid_to FROM " + quote(linkTableName(edge.LinkID)) + " WHERE tenant_id=? AND id=?"
	if lock {
		statement += " FOR UPDATE"
	}
	var start time.Time
	var end sql.NullTime
	if err := tx.QueryRowContext(ctx, managedSQL(statement, postgres), p.TenantID, edge.ID).Scan(&start, &end); err != nil {
		return err
	}
	const layout = "2006-01-02T15:04:05.000000Z"
	edge.ValidFrom, edge.ValidTo = start.UTC().Format(layout), ""
	if end.Valid {
		edge.ValidTo = end.Time.UTC().Format(layout)
	}
	return nil
}

func (h *handler) changeLinkValidity(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	header := r.Header.Get("If-Match")
	etag := bareETag(header)
	if len(r.Header.Values("If-Match")) != 1 || len(header) != 38 || header != `"`+etag+`"` || !uuidPattern.MatchString(etag) {
		writeError(w, problem(428, "precondition_required", "更正有效时间需要读取时返回的强 If-Match"))
		return
	}
	if len(r.URL.Query()) != 0 || !uuidPattern.MatchString(r.PathValue("edgeId")) {
		writeError(w, problem(422, "invalid_link_validity", "更正有效时间需要有效的关系实例标识且不接受查询参数"))
		return
	}
	current, err := h.currentLink(r.Context(), p, r.PathValue("linkId"))
	if err != nil {
		writeError(w, err)
		return
	}
	if !current.Definition.Link.Temporal {
		writeError(w, problem(422, "invalid_link_validity", "此关系未启用有效时间"))
		return
	}
	var body c.LinkValidityRequest
	if err = decode(w, r, &body); err != nil {
		writeError(w, err)
		return
	}
	body.ValidFrom, body.ValidTo, err = c.NormalizeLinkValidity(true, body.ValidFrom, body.ValidTo)
	if err != nil {
		writeError(w, problem(422, "invalid_link_validity", err.Error()))
		return
	}
	operations := []string{"link.query", "link.create", "link.delete"}
	decisions := make([]c.Decision, len(operations))
	for i, op := range operations {
		decisions[i], err = h.authorizeLink(r.Context(), p, op, current.Definition.ID)
		if err != nil {
			writeError(w, err)
			return
		}
		if i > 0 && decisions[i].State != decisions[0].State {
			writeError(w, problem(409, "authorization_changed", "授权已改变，请重新读取"))
			return
		}
	}
	plan, err := h.scopedLinkPlan(r.Context(), p, current, "")
	if err != nil {
		writeError(w, err)
		return
	}
	defer plan.close()
	source, err := h.authorize(r.Context(), p, "instance.read", plan.source.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	target, err := h.authorize(r.Context(), p, "instance.read", plan.target.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	var out c.LinkInstance
	err = h.linkFactTx(r.Context(), p, plan, current, func(tx *sql.Tx) error {
		// Match creation's lock order: endpoint rows precede relation rows.
		// Endpoints are immutable; re-read the locked edge before updating it.
		table := quote(linkTableName(current.Definition.ID))
		var sourceID, targetID string
		endpoints := "SELECT source_id,target_id FROM " + table + " WHERE tenant_id=? AND id=?"
		err := tx.QueryRowContext(r.Context(), managedSQL(endpoints, plan.postgres), p.TenantID, r.PathValue("edgeId")).Scan(&sourceID, &targetID)
		if errors.Is(err, sql.ErrNoRows) {
			return problem(404, "not_found", "关系实例不存在或不可访问")
		}
		if err != nil {
			return err
		}
		if _, err = selectManagedInstance(r.Context(), tx, plan.source.Definition, p.TenantID, sourceID, source.RowFilter, true, plan.postgres); err != nil {
			return err
		}
		if _, err = selectManagedInstance(r.Context(), tx, plan.target.Definition, p.TenantID, targetID, target.RowFilter, true, plan.postgres); err != nil {
			return err
		}
		out, err = lockedPlatformEdge(r.Context(), tx, p, current.Definition.ID, r.PathValue("edgeId"), "", plan.postgres)
		if err != nil {
			return err
		}
		if out.ETag != etag || out.SourceID != sourceID || out.TargetID != targetID {
			return problem(412, "precondition_failed", "关系实例已改变，请重新读取")
		}
		out.ValidFrom, out.ValidTo = body.ValidFrom, body.ValidTo
		if err = checkPlatformTemporalEdge(r.Context(), tx, p, current.Definition.Link, out, plan.postgres); err != nil {
			return err
		}
		if len(current.Definition.Link.Properties) > 0 {
			var payload []byte
			properties := "SELECT edge_values FROM " + table + " WHERE tenant_id=? AND id=?"
			if err = tx.QueryRowContext(r.Context(), managedSQL(properties, plan.postgres), p.TenantID, out.ID).Scan(&payload); err != nil {
				return err
			}
			if len(payload) > 0 {
				if err = json.Unmarshal(payload, &out.Values); err != nil {
					return err
				}
				if err = validateEdgeValues(current.Definition.Link, out.Values); err != nil {
					return err
				}
			}
		}
		out.ETag = c.NewID()
		update := "UPDATE " + table + " SET valid_from=?,valid_to=?,etag=? WHERE tenant_id=? AND id=? AND etag=?"
		result, err := tx.ExecContext(r.Context(), managedSQL(update, plan.postgres), temporalSQLTime(out.ValidFrom), temporalSQLEnd(out.ValidTo), out.ETag, p.TenantID, out.ID, etag)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil {
			return err
		} else if count != 1 {
			return problem(412, "precondition_failed", "关系实例已改变，请重新读取")
		}
		if err = emitLink(mutationContext(r), tx, p, plan, "link.updated", out); err != nil {
			return err
		}
		for i, op := range operations {
			if err = h.recheckLink(r.Context(), p, op, current.Definition.ID, decisions[i]); err != nil {
				return err
			}
		}
		if err = h.recheck(r.Context(), p, "instance.read", plan.source.Definition.ID, source); err != nil {
			return err
		}
		return h.recheck(r.Context(), p, "instance.read", plan.target.Definition.ID, target)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	filterEdgeValues(out.Values, decisions[0].ReadFields)
	w.Header().Set("ETag", `"`+out.ETag+`"`)
	writeJSON(w, 200, out)
}
