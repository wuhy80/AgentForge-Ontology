package data

import (
	"net/http"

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
	if saved.Query.Rows != nil {
		writeError(w, problem(422, "unsupported_saved_query", "关联行查询的字段切换需要指定关联角色"))
		return
	}
	input, schema, err := h.validateSavedInput(r.Context(), p, savedQueryInput(saved))
	if err == nil {
		err = replaceSavedQueryField(&input, schema, replacement)
	}
	if err == nil {
		input, _, err = h.validateSavedInput(r.Context(), p, input)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", `"`+etag+`"`)
	writeJSON(w, 200, input)
}

func replaceSavedQueryField(input *c.SavedQueryInput, schema *c.Schema, request c.SavedQueryFieldReplacement) error {
	from, fromOK := findProjectionProperty(schema, request.FromFieldID)
	to, toOK := findProjectionProperty(schema, request.ToFieldID)
	if !fromOK || !toOK || from.ID != request.FromFieldID || to.ID != request.ToFieldID || from.ID == to.ID ||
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
	var replacePredicate func(*c.Expression)
	replacePredicate = func(expression *c.Expression) {
		if expression == nil {
			return
		}
		replace(&expression.Field)
		for i := range expression.Args {
			replacePredicate(&expression.Args[i])
		}
	}
	q := &input.Query
	replacePredicate(q.Where)
	for i := range q.Select {
		replace(&q.Select[i])
	}
	for i := range q.OrderBy {
		replace(&q.OrderBy[i].Field)
	}
	if q.Aggregate != nil {
		for i := range q.Aggregate.GroupBy {
			replace(&q.Aggregate.GroupBy[i])
		}
		for i := range q.Aggregate.Measures {
			replace(&q.Aggregate.Measures[i].Field)
		}
	}
	if !changed {
		return problem(422, "unused_saved_query_field", "查询模板未引用此源字段")
	}
	input.Source.Kind, input.Source.Text = "visual", ""
	return nil
}
