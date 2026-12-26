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
	scopes   []*relationFilterPlan
	input    *c.Property // Authorized terminal numeric field, nil for count.
}

func isRelationCalculation(f c.Property) bool {
	return f.Calculation != nil && f.Calculation.Expression.Relation != nil
}

func (h *handler) planRelationCalculations(ctx context.Context, p c.Principal, root c.CurrentDefinition, fields []c.Property, implicit bool) ([]relationCalculation, error) {
	ctx = context.WithValue(ctx, temporalQueryContextKey{}, temporalQueryTime(ctx))
	var plans []relationCalculation
	for _, f := range fields {
		if !isRelationCalculation(f) {
			continue
		}
		ref := f.Calculation.Expression.Relation
		scopes, err := h.planCalculationPath(ctx, p, root, ref)
		if err != nil {
			var denied *apiError
			if implicit && errors.As(err, &denied) && denied.status == 403 {
				continue
			}
			return nil, err
		}
		scope := scopes[len(scopes)-1]
		plan := relationCalculation{property: f, scopes: scopes}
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
			plan.input = &input
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

func (h *handler) planCalculationPath(ctx context.Context, p c.Principal, root c.CurrentDefinition, ref *c.CalculationRelation) ([]*relationFilterPlan, error) {
	if err := ref.ValidatePath(); err != nil {
		return nil, problem(422, "invalid_calculation_path", "关联汇总路径不合法")
	}
	steps := ref.Steps()
	if len(steps) < 1 || len(steps) > c.MaxCalculationRelationHops {
		return nil, problem(422, "invalid_calculation_path", "关联汇总路径须包含1至4条关系")
	}
	scopes := make([]*relationFilterPlan, 0, len(steps))
	for _, step := range steps {
		scope, err := h.planRelationFilter(ctx, p, root, &c.RelationFilter{LinkID: step.LinkID, Direction: step.Direction, NeighborSchemaID: step.NeighborSchemaID, Operator: "exists", Where: step.Where})
		if err != nil {
			return nil, err
		}
		schema := scope.neighbor.Definition.Schema
		if scope.link.Definition.Link.StorageBinding == nil || scope.link.Definition.Link.StorageBinding.Mode != "managed" ||
			schema.StorageBinding != nil || schema.Mode != "schema_2_db" || schema.StorageLayout != "single" {
			return nil, problem(422, "unsupported_calculation", "关联汇总仅支持平台托管关系和对象")
		}
		if _, err := c.CalculationConditionFields(schema, step.Where, true); err != nil {
			return nil, problem(422, "invalid_calculation_condition", "关联汇总条件不合法或引用了不可用字段")
		}
		scopes = append(scopes, scope)
		root = scope.neighbor
	}
	return scopes, nil
}

func rollupDecision(decision c.Decision, plans []relationCalculation) c.Decision {
	for _, plan := range plans {
		for _, s := range plan.scopes {
			decision = linkBoundDecision(decision, s.neighborDecision, s.linkDecision, s.linkPlan, s.link)
			decision.State = digest([]any{decision.State, s.discovery})
		}
	}
	return decision
}

func (h *handler) gateRollups(ctx context.Context, tx *sql.Tx, p c.Principal, root c.CurrentDefinition, plans []relationCalculation) error {
	if len(plans) == 0 {
		return h.readGate(ctx, tx, p, root)
	}
	// Match ordinary Link writers: lock endpoint gates by ID, then Link gates.
	models := map[string]c.CurrentDefinition{root.Definition.ID: root}
	links := map[string]c.CurrentDefinition{}
	for _, plan := range plans {
		for _, s := range plan.scopes {
			models[s.neighbor.Definition.ID] = s.neighbor
			links[s.link.Definition.ID] = s.link
		}
	}
	for _, group := range []map[string]c.CurrentDefinition{models, links} {
		ids := make([]string, 0, len(group))
		for id := range group {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			if err := h.readGate(ctx, tx, p, group[id]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *handler) recheckRollups(ctx context.Context, p c.Principal, plans []relationCalculation) error {
	for _, plan := range plans {
		for _, scope := range plan.scopes {
			if err := h.recheckRelationFilter(ctx, p, scope); err != nil {
				return err
			}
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
	ref := plan.property.Calculation.Expression.Relation
	op := plan.property.Calculation.Expression.Op
	if op != "count" && op != "sum" && op != "avg" && op != "min" && op != "max" {
		return problem(422, "unsupported_calculation", "不支持的关联汇总运算")
	}
	frontier := make(map[string]*calculationVertex, len(items))
	for _, item := range items {
		frontier[item.ID] = &calculationVertex{roots: map[string]bool{item.ID: true}}
	}
	for i, step := range ref.Steps() {
		if len(frontier) == 0 {
			break
		}
		var input *c.Property
		if i == len(plan.scopes)-1 {
			input = plan.input
		}
		var err error
		frontier, err = readCalculationStep(ctx, tx, plan.scopes[i], step, input, frontier, remaining)
		if err != nil {
			return err
		}
	}
	values := make(map[string]*relationAggregate)
	for _, vertex := range frontier {
		if !vertex.value.Valid {
			continue
		}
		number, ok := new(big.Rat).SetString(vertex.value.String)
		if !ok {
			return problem(500, "calculation_input_invalid", "关联汇总的数值不可用")
		}
		for rootID := range vertex.roots {
			if values[rootID] == nil {
				values[rootID] = &relationAggregate{}
			}
			values[rootID].add(op, number)
		}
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

type calculationVertex struct {
	roots map[string]bool
	value sql.NullString
}

// Every visible root-edge expansion consumes budget before deduplication.
// Keeping a distinct frontier per root avoids multiplying paths at later hops.
func readCalculationStep(ctx context.Context, tx *sql.Tx, s *relationFilterPlan, step c.CalculationRelationStep, input *c.Property, frontier map[string]*calculationVertex, remaining *int) (map[string]*calculationVertex, error) {
	anchor, other := "source_id", "target_id"
	if step.Direction == "in" {
		anchor, other = other, anchor
	}
	compiler := expressionCompiler{schema: s.neighbor.Definition.Schema, allowed: []string{"*"}, column: func(f c.Property) (string, error) { return "n." + quote(columnName(f.ID)), nil }}
	filter, args, err := compiler.compile(s.neighborDecision.RowFilter, 0)
	if err != nil {
		return nil, err
	}
	conditionCompiler := expressionCompiler{schema: s.neighbor.Definition.Schema, allowed: s.neighborDecision.ReadFields, column: compiler.column}
	condition, conditionArgs, err := conditionCompiler.compile(step.Where, 0)
	if err != nil {
		return nil, err
	}
	column := "1"
	if input != nil {
		column = "n." + quote(columnName(input.ID))
	}
	params := []any{s.root.Definition.TenantID}
	ids := make([]string, 0, len(frontier))
	for id := range frontier {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		params = append(params, id)
	}
	params = append(params, args...)
	params = append(params, conditionArgs...)
	temporal, temporalArgs := temporalLinkPredicate(s.link.Definition.Link, "e", s.asOf)
	if temporal != "" {
		params = append(params, temporalArgs...)
		temporal = " AND (" + temporal + ")"
	}
	params = append(params, *remaining+1)
	statement := "SELECT e." + anchor + ",n.id," + column + " FROM " + quote(linkTableName(s.link.Definition.ID)) + " e JOIN " + quote(tableName(s.neighbor.Definition.ID)) +
		" n ON e.tenant_id=n.tenant_id AND e." + other + "=n.id WHERE e.tenant_id=? AND e." + anchor + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ") AND (" + filter + ") AND (" + condition + ")" + temporal + " LIMIT ?"
	postgres := s.linkPlan.postgres
	rows, err := tx.QueryContext(ctx, managedSQL(statement, postgres), params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	next := make(map[string]*calculationVertex)
	for rows.Next() {
		var id, neighborID string
		var value sql.NullString
		if err := rows.Scan(&id, &neighborID, &value); err != nil {
			return nil, err
		}
		// PostgreSQL NUMERIC can contain NaN even with a declared precision.
		if postgres && input != nil && input.DataType == "decimal" && value.Valid {
			if _, err := managedReadValue(*input, value.String, postgres); err != nil {
				return nil, err
			}
		}
		for rootID := range frontier[id].roots {
			if *remaining == 0 {
				return nil, problem(422, "calculation_relation_budget", "当前页的关联汇总展开超过4096次，请缩小分页或查询范围")
			}
			*remaining--
			if next[neighborID] == nil {
				next[neighborID] = &calculationVertex{roots: map[string]bool{}, value: value}
			}
			next[neighborID].roots[rootID] = true
		}
	}
	return next, rows.Err()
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
