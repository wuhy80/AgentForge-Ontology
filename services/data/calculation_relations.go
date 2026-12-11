package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type relationCalculation struct {
	property c.Property
	scope    *relationFilterPlan
}

func isRelationCalculation(f c.Property) bool {
	return f.Calculation != nil && f.Calculation.Expression.Relation != nil
}

func (h *handler) planRelationCalculations(ctx context.Context, p c.Principal, root c.CurrentDefinition, fields []c.Property, implicit bool) ([]relationCalculation, error) {
	var plans []relationCalculation
	for _, f := range fields {
		if !isRelationCalculation(f) {
			continue
		}
		ref := f.Calculation.Expression.Relation
		scope, err := h.planRelationFilter(ctx, p, root, &c.RelationFilter{LinkID: ref.LinkID, Direction: ref.Direction, NeighborSchemaID: ref.NeighborSchemaID, Operator: "exists"})
		if err != nil {
			var denied *apiError
			if implicit && errors.As(err, &denied) && denied.status == 403 {
				continue
			}
			return nil, err
		}
		if scope.link.Definition.Link.StorageBinding == nil || scope.link.Definition.Link.StorageBinding.Mode != "managed" || scope.neighbor.Definition.Schema.StorageBinding != nil {
			return nil, problem(422, "unsupported_calculation", "关联汇总仅支持平台托管关系和对象")
		}
		if ref.FieldID != "" {
			input, ok := findProperty(scope.neighbor.Definition.Schema, ref.FieldID)
			if !ok || input.ID != ref.FieldID || input.Deprecated || (input.DataType != "int64" && input.DataType != "decimal") {
				return nil, problem(422, "invalid_calculation_field", "汇总输入已不可用")
			}
			if !fieldAllowed(scope.neighborDecision.ReadFields, ref.FieldID) {
				if implicit {
					continue
				}
				return nil, problem(403, "forbidden_field", "无权读取关联汇总的输入字段")
			}
		}
		plans = append(plans, relationCalculation{f, scope})
	}
	return plans, nil
}

func rollupDecision(decision c.Decision, plans []relationCalculation) c.Decision {
	for _, plan := range plans {
		s := plan.scope
		decision = linkBoundDecision(decision, s.neighborDecision, s.linkDecision, s.linkPlan, s.link)
		decision.State = digest([]any{decision.State, s.discovery})
	}
	return decision
}

func (h *handler) gateRollups(ctx context.Context, tx *sql.Tx, p c.Principal, root c.CurrentDefinition, plans []relationCalculation) error {
	if len(plans) == 0 {
		return h.gate(ctx, tx, p, root)
	}
	// Match ordinary Link writers: lock endpoint gates by ID, then Link gates.
	models := map[string]c.CurrentDefinition{root.Definition.ID: root}
	links := map[string]c.CurrentDefinition{}
	for _, plan := range plans {
		s := plan.scope
		models[s.neighbor.Definition.ID] = s.neighbor
		links[s.link.Definition.ID] = s.link
	}
	for _, group := range []map[string]c.CurrentDefinition{models, links} {
		ids := make([]string, 0, len(group))
		for id := range group {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			if err := h.gate(ctx, tx, p, group[id]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *handler) recheckRollups(ctx context.Context, p c.Principal, plans []relationCalculation) error {
	for _, plan := range plans {
		if err := h.recheckRelationFilter(ctx, p, plan.scope); err != nil {
			return err
		}
	}
	return nil
}

// The root query has already selected this page's authorized IDs in the same
// transaction. Read only the contributions visible through the neighbor policy.
func applyRelationCalculations(ctx context.Context, tx *sql.Tx, items []c.Instance, plans []relationCalculation) error {
	if len(items) == 0 || len(plans) == 0 {
		return nil
	}
	remaining := 4096
	for _, plan := range plans {
		if err := applyRelationCalculation(ctx, tx, items, plan, &remaining); err != nil {
			return err
		}
	}
	return nil
}

func applyRelationCalculation(ctx context.Context, tx *sql.Tx, items []c.Instance, plan relationCalculation, remaining *int) error {
	s := plan.scope
	ref := plan.property.Calculation.Expression.Relation
	anchor, other := "source_id", "target_id"
	if ref.Direction == "in" {
		anchor, other = other, anchor
	}
	compiler := expressionCompiler{schema: s.neighbor.Definition.Schema, allowed: []string{"*"}, column: func(f c.Property) (string, error) { return "n." + quote(columnName(f.ID)), nil }}
	filter, args, err := compiler.compile(s.neighborDecision.RowFilter, 0)
	if err != nil {
		return err
	}
	column := "1"
	if ref.FieldID != "" {
		column = "n." + quote(columnName(ref.FieldID))
	}
	params := []any{s.root.Definition.TenantID}
	for _, item := range items {
		params = append(params, item.ID)
	}
	params = append(params, args...)
	params = append(params, *remaining+1)
	statement := "SELECT e." + anchor + "," + column + " FROM " + quote(linkTableName(s.link.Definition.ID)) + " e JOIN " + quote(tableName(s.neighbor.Definition.ID)) +
		" n ON e.tenant_id=n.tenant_id AND e." + other + "=n.id WHERE e.tenant_id=? AND e." + anchor + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(items)), ",") + ") AND (" + filter + ") LIMIT ?"
	rows, err := tx.QueryContext(ctx, statement, params...)
	if err != nil {
		return err
	}
	defer rows.Close()
	sums := make(map[string]*big.Rat)
	for rows.Next() {
		if *remaining == 0 {
			return problem(422, "calculation_relation_budget", "当前页的关联汇总输入超过4096行，请缩小分页或查询范围")
		}
		*remaining--
		var id string
		var value sql.NullString
		if err := rows.Scan(&id, &value); err != nil {
			return err
		}
		if !value.Valid {
			continue
		}
		number, ok := new(big.Rat).SetString(value.String)
		if !ok {
			return problem(500, "calculation_input_invalid", "关联汇总的数值不可用")
		}
		if sums[id] == nil {
			sums[id] = new(big.Rat)
		}
		sums[id].Add(sums[id], number)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range items {
		n := sums[item.ID]
		if n == nil && ref.FieldID != "" {
			item.Values[plan.property.ID] = json.RawMessage("null")
			continue
		}
		if n == nil {
			n = new(big.Rat)
		}
		value, _ := json.Marshal(n.FloatString(plan.property.Scale))
		if _, err := typedValue(plan.property, value); err != nil {
			return fieldProblem(plan.property.ID, problem(422, "calculation_overflow", "关联汇总超出属性声明精度"))
		}
		item.Values[plan.property.ID] = value
	}
	return nil
}
