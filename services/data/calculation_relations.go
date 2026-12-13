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
		scope, err := h.planRelationFilter(ctx, p, root, &c.RelationFilter{LinkID: ref.LinkID, Direction: ref.Direction, NeighborSchemaID: ref.NeighborSchemaID, Operator: "exists", Where: ref.Where})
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
		if _, err := c.CalculationConditionFields(scope.neighbor.Definition.Schema, ref.Where, true); err != nil {
			return nil, problem(422, "invalid_calculation_condition", "关联汇总条件不合法或引用了不可用字段")
		}
		if ref.FieldID != "" {
			input, ok := findProperty(scope.neighbor.Definition.Schema, ref.FieldID)
			if !ok || input.ID != ref.FieldID || input.Deprecated || input.Calculation != nil || (input.DataType != "int64" && input.DataType != "decimal") {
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
	conditionCompiler := expressionCompiler{schema: s.neighbor.Definition.Schema, allowed: s.neighborDecision.ReadFields, column: compiler.column}
	condition, conditionArgs, err := conditionCompiler.compile(ref.Where, 0)
	if err != nil {
		return err
	}
	op := plan.property.Calculation.Expression.Op
	if op != "count" && op != "sum" && op != "avg" && op != "min" && op != "max" {
		return problem(422, "unsupported_calculation", "不支持的关联汇总运算")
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
	params = append(params, conditionArgs...)
	params = append(params, *remaining+1)
	statement := "SELECT e." + anchor + "," + column + " FROM " + quote(linkTableName(s.link.Definition.ID)) + " e JOIN " + quote(tableName(s.neighbor.Definition.ID)) +
		" n ON e.tenant_id=n.tenant_id AND e." + other + "=n.id WHERE e.tenant_id=? AND e." + anchor + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(items)), ",") + ") AND (" + filter + ") AND (" + condition + ") LIMIT ?"
	rows, err := tx.QueryContext(ctx, statement, params...)
	if err != nil {
		return err
	}
	defer rows.Close()
	values := make(map[string]*relationAggregate)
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
		if values[id] == nil {
			values[id] = &relationAggregate{}
		}
		values[id].add(op, number)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range items {
		aggregate := values[item.ID]
		if aggregate == nil && op != "count" {
			item.Values[plan.property.ID] = json.RawMessage("null")
			continue
		}
		if aggregate == nil {
			aggregate = &relationAggregate{}
		}
		value, _ := json.Marshal(aggregate.result(op).FloatString(plan.property.Scale))
		if _, err := typedValue(plan.property, value); err != nil {
			return fieldProblem(plan.property.ID, problem(422, "calculation_overflow", "关联汇总超出属性声明精度"))
		}
		item.Values[plan.property.ID] = value
	}
	return nil
}

// Keep exact contributions until the final output rounding, including the
// average denominator. NULL rows consume the query budget but never enter it.
type relationAggregate struct {
	value big.Rat
	count int64
}

func (a *relationAggregate) add(op string, number *big.Rat) {
	switch op {
	case "min":
		if a.count == 0 || number.Cmp(&a.value) < 0 {
			a.value.Set(number)
		}
	case "max":
		if a.count == 0 || number.Cmp(&a.value) > 0 {
			a.value.Set(number)
		}
	default:
		a.value.Add(&a.value, number)
	}
	a.count++
}

func (a *relationAggregate) result(op string) *big.Rat {
	if op == "avg" && a.count > 0 {
		return new(big.Rat).Quo(&a.value, new(big.Rat).SetInt64(a.count))
	}
	return &a.value
}
