package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) savedQueryReplacePreviewHTTP(w http.ResponseWriter, r *http.Request) {
	p, err := h.savedQueryPrincipal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	etag, err := savedQueryPrecondition(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var replacement c.SavedQueryFieldReplacement
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := decode(w, r, &replacement); err != nil {
		writeError(w, err)
		return
	}
	saved, err := h.loadSavedQuery(r.Context(), p, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	if saved.ETag != etag {
		writeError(w, problem(412, "precondition_failed", "查询模板已变化，请刷新目录"))
		return
	}
	input, err := h.checkedSavedQueryReplacement(r.Context(), p, saved, replacement)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", `"`+etag+`"`)
	writeJSON(w, 200, input)
}

func (h *handler) checkedSavedQueryReplacement(ctx context.Context, p c.Principal, saved c.SavedQuery, replacement c.SavedQueryFieldReplacement) (c.SavedQueryInput, error) {
	input, schema, err := h.validateSavedInput(ctx, p, savedQueryInput(saved))
	if err == nil {
		err = replaceSavedQueryField(&input, schema, replacement)
	}
	if err == nil {
		input, _, err = h.validateSavedInput(ctx, p, input)
	}
	return input, err
}

func (h *handler) savedQueryReplaceBatchHTTP(preview bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := h.savedQueryPrincipal(r)
		if err != nil {
			writeError(w, err)
			return
		}
		var input c.SavedQueryReplacementBatch
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := decode(w, r, &input); err != nil {
			writeError(w, err)
			return
		}
		out, err := h.replaceSavedQueryBatch(r, p, input, preview)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, c.SavedQueryPage{Data: out})
	}
}

func (h *handler) replaceSavedQueryBatch(r *http.Request, p c.Principal, input c.SavedQueryReplacementBatch, preview bool) ([]c.SavedQuerySummary, error) {
	if !uuidPattern.MatchString(input.SchemaID) || len(input.Items) == 0 || len(input.Items) > c.MaxSavedQueryReplacementBatch {
		return nil, problem(422, "invalid_saved_query_batch", "请选择同一模型及 1 至 8 份保存查询")
	}
	ctx := r.Context()
	seen := map[string]bool{}
	var definitions []string
	var enumIDs []string
	type change struct {
		summary c.SavedQuerySummary
		body    []byte
	}
	changes := make([]change, 0, len(input.Items))
	for _, item := range input.Items {
		if seen[item.ID] || item.ETag == "" {
			return nil, problem(422, "invalid_saved_query_batch", "批量切换须提供不重复的模板 ID 及各自的 ETag")
		}
		seen[item.ID] = true
		saved, err := h.loadSavedQuery(ctx, p, item.ID)
		if err != nil {
			return nil, err
		}
		if saved.ETag != item.ETag {
			return nil, problem(412, "precondition_failed", "所选查询已变化，请刷新后重新预览")
		}
		schemaID := saved.Query.From.SchemaID
		if rows := saved.Query.Rows; rows != nil {
			schemaID = ""
			for _, node := range rows.Nodes {
				if node.ID == item.NodeID {
					schemaID = node.SchemaID
					break
				}
			}
		}
		if schemaID != input.SchemaID {
			return nil, problem(422, "invalid_saved_query_batch", "所选模板的目标角色必须引用同一模型")
		}
		candidate, err := h.checkedSavedQueryReplacement(ctx, p, saved, c.SavedQueryFieldReplacement{
			NodeID: item.NodeID, FromFieldID: input.FromFieldID, ToFieldID: input.ToFieldID,
		})
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(candidate)
		if err != nil {
			return nil, err
		}
		definitions = append(definitions, savedQueryDefinitionIDs(candidate.Query)...)
		enumIDs = append(enumIDs, savedQueryEnumIDs(candidate.Parameters)...)
		changes = append(changes, change{summary: saved.SavedQuerySummary, body: body})
	}
	if !preview {
		slices.SortFunc(changes, func(a, b change) int { return strings.Compare(a.summary.ID, b.summary.ID) })
		now := time.Now().UTC().Truncate(time.Microsecond)
		err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
			if err := h.lockSavedQueryDefinitionIDs(r, tx, p.TenantID, definitions); err != nil {
				return err
			}
			for i := range changes {
				item := &changes[i]
				next := digest([]any{item.summary.ID, c.NewID(), item.body})
				res, err := tx.ExecContext(ctx, h.platformBind(`UPDATE af_data_saved_queries SET template_json=?,etag=?,updated_at=?
					WHERE tenant_id=? AND user_id=? AND id=? AND etag=?`), string(item.body), next, now,
					p.TenantID, p.Subject, item.summary.ID, item.summary.ETag)
				if err != nil {
					return err
				}
				count, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if count != 1 {
					return problem(412, "precondition_failed", "所选查询已变化，本次批量切换未保存")
				}
				item.summary.ETag, item.summary.UpdatedAt = next, now.Format(time.RFC3339Nano)
			}
			return h.confirmSavedQueryEnums(ctx, p.TenantID, enumIDs)
		})
		if err != nil {
			return nil, platformWriteError(err)
		}
	}
	out := make([]c.SavedQuerySummary, 0, len(changes))
	for _, item := range changes {
		out = append(out, item.summary)
	}
	return out, nil
}

func replaceSavedQueryField(input *c.SavedQueryInput, schema *c.Schema, request c.SavedQueryFieldReplacement) error {
	fromID, toID := request.FromFieldID, request.ToFieldID
	if rows := input.Query.Rows; rows != nil {
		if !slices.ContainsFunc(rows.Nodes, func(node c.RowQueryNode) bool { return node.ID == request.NodeID }) ||
			strings.Contains(fromID, ".") || strings.Contains(toID, ".") {
			return problem(422, "invalid_saved_query_role", "请选择当前关联角色及该角色的稳定字段 ID")
		}
		fromID, toID = request.NodeID+"."+fromID, request.NodeID+"."+toID
	} else if request.NodeID != "" {
		return problem(422, "invalid_saved_query_role", "单模型模板不使用关联角色")
	}
	from, fromOK := findProjectionProperty(schema, fromID)
	to, toOK := findProjectionProperty(schema, toID)
	if !fromOK || !toOK || from.ID != fromID || to.ID != toID || from.ID == to.ID ||
		to.Deprecated || from.DataType != to.DataType || from.FileKind != to.FileKind ||
		from.Precision != to.Precision || from.Scale != to.Scale || from.Nullable != to.Nullable || from.EnumID != to.EnumID {
		return problem(422, "incompatible_saved_query_field", "请选择同类型、精度、可空性及枚举的有效目标字段")
	}
	changed := false
	replace := func(field *string) {
		if *field == from.ID {
			*field = to.ID
			changed = true
		}
	}
	walkSavedQueryFields(&input.Query, replace)
	if !changed {
		return problem(422, "unused_saved_query_field", "查询模板未引用此源字段")
	}
	input.Source.Kind, input.Source.Text = "visual", ""
	return nil
}

func walkSavedQueryFields(q *c.QuerySpec, visit func(*string)) {
	walkSavedPredicate(q.Where, visit)
	for i := range q.Select {
		visit(&q.Select[i])
	}
	for i := range q.OrderBy {
		visit(&q.OrderBy[i].Field)
	}
	if q.Aggregate != nil {
		for i := range q.Aggregate.GroupBy {
			visit(&q.Aggregate.GroupBy[i])
		}
		for i := range q.Aggregate.Measures {
			visit(&q.Aggregate.Measures[i].Field)
		}
	}
}

func walkSavedPredicate(expression *c.Expression, visit func(*string)) {
	if expression == nil {
		return
	}
	visit(&expression.Field)
	for i := range expression.Args {
		walkSavedPredicate(&expression.Args[i], visit)
	}
}
