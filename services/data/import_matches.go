package data

import (
	"bytes"
	"context"
	"net/http"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) importMatchHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var input c.ImportMatchRequest
	if err = decode(w, r, &input); err != nil {
		writeError(w, err)
		return
	}
	if len(input.Values) < 1 || len(input.Values) > 100 {
		writeError(w, problem(422, "import_match_budget", "一次匹配需要1至100个值"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), dataRequestTimeout)
	defer cancel()
	current, err := h.current(ctx, p.TenantID, r.PathValue("schemaId"))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := validateSchema(current.Definition); err != nil {
		writeError(w, err)
		return
	}
	decision, err := h.authorize(ctx, p, "instance.query", current.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	var originalSource *c.DataSource
	if current.Definition.Schema != nil && current.Definition.Schema.StorageBinding != nil {
		tables, err := h.mappedTables(ctx, current.Definition, false)
		if err != nil {
			writeError(w, err)
			return
		}
		if len(tables) != 1 {
			closeMappedTables(tables)
			writeError(w, problem(422, "import_match_source", "关联匹配暂只支持单主表来源"))
			return
		}
		copy := tables[0].source
		originalSource = &copy
		closeMappedTables(tables)
	}
	field, exists := findProperty(current.Definition.Schema, input.FieldID)
	if !exists || field.ID != input.FieldID || field.Deprecated || field.Calculation != nil || field.FileKind != "" || field.DataType == "longtext" {
		writeError(w, problem(422, "import_match_field", "请选择当前模型的普通标量匹配字段"))
		return
	}
	if !fieldAllowed(decision.ReadFields, field.ID) {
		writeError(w, problem(403, "forbidden_field", "无权读取匹配字段"))
		return
	}
	result := c.ImportMatchResult{SchemaID: current.Definition.ID, FieldID: field.ID, Matches: []c.ImportMatch{}}
	for index, value := range input.Values {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			writeError(w, problem(422, "import_match_value", "匹配值不能为NULL"))
			return
		}
		if _, err = typedValue(field, value); err != nil {
			writeError(w, fieldProblem(field.ID, err))
			return
		}
		if err = c.ValidateEnumValue(field, value, true); err != nil {
			writeError(w, problem(422, "import_match_value", "匹配值不属于当前枚举"))
			return
		}
		rows, queryErr := h.executeQuery(ctx, p, c.QuerySpec{From: c.Source{SchemaID: current.Definition.ID}, Select: []string{field.ID}, Where: &c.Expression{Op: "eq", Field: field.ID, Value: value}, Page: c.Page{Limit: 2}})
		if queryErr != nil {
			writeError(w, queryErr)
			return
		}
		match := c.ImportMatch{Index: index, Status: "not_found"}
		if len(rows.Data) == 1 && !rows.HasMore {
			match.Status = "matched"
			match.ID = rows.Data[0].ID
		} else if len(rows.Data) > 1 || rows.HasMore {
			match.Status = "ambiguous"
		}
		result.Matches = append(result.Matches, match)
	}
	if err = h.recheck(ctx, p, "instance.query", current.Definition.ID, decision); err != nil {
		writeError(w, err)
		return
	}
	latest, err := h.current(ctx, p.TenantID, current.Definition.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if latest.ETag != current.ETag || c.EnumContextDigest(latest.Definition) != c.EnumContextDigest(current.Definition) {
		writeError(w, problem(409, "definition_changed", "匹配模型已改变，请重新预览"))
		return
	}
	if originalSource != nil {
		fresh, _, err := h.loadSource(ctx, p.TenantID, originalSource.ID)
		if err != nil {
			writeError(w, err)
			return
		}
		if !fresh.Enabled || fresh.ETag != originalSource.ETag {
			writeError(w, problem(409, "source_changed", "匹配来源已改变，请重新预览"))
			return
		}
	}
	writeJSON(w, 200, result)
}
