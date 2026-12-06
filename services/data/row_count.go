package data

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func rowCountFields(q c.QuerySpec, resolve ...func(string) (c.Property, error)) ([]c.Property, error) {
	a := q.Aggregate
	if len(a.GroupBy) > c.MaxAggregateGroupFields || len(q.Select) != 0 || len(q.OrderBy) != 0 ||
		len(a.Measures) == 0 || len(a.Measures) > c.MaxAggregateMeasures {
		return nil, problem(422, "unsupported_row_aggregate", "关联计数需要空投影且最多三个分组字段，按分组字段排序")
	}
	fields := make([]c.Property, 0, len(a.Measures))
	seen := map[string]bool{}
	for _, m := range a.Measures {
		if !aggregateMeasureID.MatchString(m.ID) || seen[m.ID] || len(m.Name) > 128 ||
			(!rowNumericMeasure(m.Op) && m.Op != "count" && m.Op != "countDistinct") || (m.Op != "count" && m.Field == "") {
			return nil, problem(422, "invalid_row_aggregate", "关联汇总需要唯一指标 ID 和有效汇总操作")
		}
		seen[m.ID] = true
		if rowNumericMeasure(m.Op) {
			role, fieldID, scoped := strings.Cut(m.Field, ".")
			if !scoped || fieldID == "" || !rowAggregateRole(q.Rows.Nodes, role) {
				return nil, problem(422, "invalid_row_aggregate", "关联数值汇总需要对象角色及稳定属性 ID")
			}
			if len(resolve) == 0 {
				continue
			}
			source, err := resolve[0](m.Field)
			if err != nil {
				return nil, err
			}
			if source.Calculation != nil || (source.DataType != "int64" && source.DataType != "decimal") || source.Scale > 30 {
				return nil, problem(422, "aggregate_type_unsupported", "关联数值汇总仅支持已存储的 int64 或 decimal 属性")
			}
			name := m.Name
			if name == "" {
				name = strings.ToUpper(m.Op) + "(" + source.Name + ")"
			}
			field := c.Property{ID: m.ID, Name: name, DataType: source.DataType, Precision: source.Precision, Scale: source.Scale, Nullable: true, ReadOnly: true}
			if m.Op == "sum" || m.Op == "avg" {
				field.DataType, field.Precision = "decimal", 65
			}
			if m.Op == "avg" {
				field.Scale = min(source.Scale+4, 30)
			}
			fields = append(fields, field)
			continue
		}
		if m.Field != "" {
			if !rowAggregateRole(q.Rows.Nodes, m.Field) {
				return nil, problem(422, "invalid_row_aggregate", "关联计数的字段必须是对象节点 ID")
			}
		}
		name := m.Name
		if name == "" {
			name = "路径数"
			for _, node := range q.Rows.Nodes {
				if node.ID == m.Field {
					name = node.Alias + " · 路径数"
					if m.Op == "countDistinct" {
						name = node.Alias + " · 对象去重数"
					}
					break
				}
			}
		}
		fields = append(fields, c.Property{ID: m.ID, Name: name, DataType: "int64", ReadOnly: true})
	}
	return fields, nil
}

func rowNumericMeasure(op string) bool {
	return op == "sum" || op == "avg" || op == "min" || op == "max"
}

func rowAggregateRole(nodes []c.RowQueryNode, id string) bool {
	for _, node := range nodes {
		if node.ID == id {
			return true
		}
	}
	return false
}

func readRowCounts(ctx context.Context, runner rowQueryRunner, compiled rowCompiledQuery) (c.QueryResult, error) {
	rows, err := runner.QueryContext(ctx, compiled.SQL, compiled.Args...)
	if err != nil {
		return c.QueryResult{}, err
	}
	defer rows.Close()
	out := c.QueryResult{Data: []c.Instance{}, Fields: compiled.Fields, AggregateMode: true, AggregateRows: []c.AggregateRow{}}
	budget, err := newQueryBudget(safeQueryProperties(compiled.Fields))
	if err != nil {
		return c.QueryResult{}, err
	}
	for rows.Next() {
		if len(out.AggregateRows) >= c.MaxAggregateGroups {
			return c.QueryResult{}, problem(422, "aggregate_group_budget", "关联计数超过分组预算，请缩小查询范围")
		}
		values, dest := make([]any, len(compiled.Fields)), make([]any, len(compiled.Fields))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return c.QueryResult{}, err
		}
		if err := budget.checkDatabaseRow(values); err != nil {
			return c.QueryResult{}, err
		}
		item := c.AggregateRow{Values: make(map[string]json.RawMessage, len(values))}
		for i, field := range compiled.Fields {
			raw, err := mappedRawValue(field, values[i])
			if err != nil {
				return c.QueryResult{}, err
			}
			item.Values[field.ID] = raw
		}
		if err := budget.add(item); err != nil {
			return c.QueryResult{}, err
		}
		out.AggregateRows = append(out.AggregateRows, item)
	}
	return out, rows.Err()
}

func rowCountOffset(p c.Principal, plan *rowQueryPlan, token, fingerprint, secret string) (int, error) {
	if token == "" {
		return 0, nil
	}
	cursor, err := parseBoundCursor(secret, token, false)
	if err != nil {
		return 0, err
	}
	start, err := strconv.Atoi(cursor.LastID)
	if err != nil || start < 1 || start > c.MaxAggregateGroups || cursor.TenantID != p.TenantID ||
		cursor.Subject != p.Subject || cursor.SchemaID != plan.nodes[0].node.SchemaID || cursor.Digest != plan.definitions ||
		cursor.Authorization != plan.authorization || cursor.Fingerprint != fingerprint || len(cursor.LastValue) != 0 {
		return 0, problem(422, "invalid_cursor", "关联统计条件或授权已改变，请重新运行")
	}
	return start, nil
}

func pageRowCounts(p c.Principal, plan *rowQueryPlan, compiled rowCompiledQuery, secret string, result c.QueryResult) (c.QueryResult, error) {
	start := min(compiled.Offset, len(result.AggregateRows))
	end := min(start+compiled.Limit, len(result.AggregateRows))
	result.HasMore = end < len(result.AggregateRows)
	result.AggregateRows = result.AggregateRows[start:end]
	if !result.HasMore {
		return result, nil
	}
	var err error
	result.NextCursor, err = signCursor(secret, pageCursor{Fingerprint: compiled.Fingerprint, TenantID: p.TenantID,
		Subject: p.Subject, SchemaID: plan.nodes[0].node.SchemaID, Digest: plan.definitions, Authorization: plan.authorization,
		LastID: strconv.Itoa(end), Expires: time.Now().Add(15 * time.Minute).Unix()})
	return result, err
}
