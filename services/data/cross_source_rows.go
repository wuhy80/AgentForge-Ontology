package data

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// A role contains only authorized primary-table values referenced by this query.
// Related source databases receive key predicates, never another source's
// business columns. The platform evaluates the final expressions over a
// statement-local JSON_TABLE after all joins and LEFT null extensions.
type crossRowRole struct {
	fields []c.Property
	values map[string][]json.RawMessage
}

const maxCrossSourceAggregatePaths = 4096

func crossRowBudgetError() error {
	return problem(422, "cross_source_row_budget", "跨源关联的中间行数或字节数超过预算")
}

func crossRowEdges(ctx context.Context, tenant string, edge rowQueryEdge, rootKeys []any) (*crossSourceEdges, error) {
	plan := edge.plan
	b := edge.current.Definition.Link.StorageBinding
	from, to := plan.sourceTables[0], plan.targetTables[0]
	table, fromColumn, toColumn := plan.junction, b.SourceColumn, b.TargetColumn
	if b.Mode == "foreign_key" {
		if b.ForeignKeySide == "source" {
			table, fromColumn, toColumn = from, from.keyColumn, b.ForeignKeyColumn
		} else {
			table, fromColumn, toColumn = to, b.ForeignKeyColumn, to.keyColumn
		}
	}
	if edge.join.Direction == "in" {
		from, to = to, from
		fromColumn, toColumn = toColumn, fromColumn
	}
	for _, end := range []struct {
		table  *mappedTable
		column string
	}{{from, fromColumn}, {to, toColumn}} {
		key, _ := end.table.column(end.table.keyColumn)
		column, ok := table.column(end.column)
		kind := mappedKeyProperty(end.table).DataType
		if !ok || !crossSourceKeyCompatible(kind, end.table.source.Driver, key) || !crossSourceKeyCompatible(kind, table.source.Driver, column) {
			return nil, problem(422, "incompatible_link_key", "跨源路径的每一跳均须使用匹配的 int64 或 UUID 端点键")
		}
	}
	return readCrossSourceEdges(ctx, tenant, table, from, to, fromColumn, toColumn, rootKeys)
}

func readCrossRowRole(ctx context.Context, node rowQueryNode, tenant string, keys []any, needed map[string]bool, budget *jsonBudget) (crossRowRole, error) {
	table := node.table
	out := crossRowRole{values: map[string][]json.RawMessage{}}
	columns := []string{table.quoted(table.keyColumn)}
	for _, field := range node.current.Definition.Schema.Properties {
		if needed[node.node.ID+"."+field.ID] {
			if field.DataType == "decimal" && field.Scale > 30 {
				return out, problem(422, "cross_source_decimal_scale", "跨源关联的小数属性最多支持 30 位小数")
			}
			out.fields = append(out.fields, field)
			columns = append(columns, table.quoted(field.Mapping.Column))
		}
	}
	compiler := expressionCompiler{schema: node.current.Definition.Schema, allowed: []string{"*"}, column: mappedFilterColumn([]*mappedTable{table}), parameter: mappedParameter(table.source.Driver)}
	auth, args, err := compiler.compile(node.decision.RowFilter, 0)
	if err != nil {
		return out, err
	}
	scope := crossSourceTenantPredicate(table, tenant)
	where := "(" + auth + ") AND " + scope.SQL
	args = append(args, scope.Args...)
	if keys != nil {
		predicate := crossSourceKeyPredicate(table, keys)
		where += " AND " + predicate.SQL
		args = append(args, predicate.Args...)
	}
	statement := "SELECT " + strings.Join(columns, ",") + " FROM " + table.qualified() + " WHERE " + where + " LIMIT " + strconv.Itoa(crossSourceLinkKeyLimit+1)
	rows, err := table.db.QueryContext(ctx, sourceBind(table.source.Driver, statement), args...)
	if err != nil {
		return out, problem(503, "source_query_failed", "无法读取跨源关联的授权对象")
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.values) == crossSourceLinkKeyLimit {
			return out, crossRowBudgetError()
		}
		values, dest := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return out, problem(409, "source_drift", "关联端数据与声明的类型不符")
		}
		if err := budget.checkDatabaseRow(values); err != nil {
			return out, crossRowBudgetError()
		}
		id, err := mappedDatabaseID(table, values[0])
		if err != nil {
			return out, err
		}
		if _, err = crossSourceEdgeKey(table, id); err != nil {
			return out, err
		}
		data := make([]json.RawMessage, len(columns))
		data[0], _ = json.Marshal(id)
		for i, field := range out.fields {
			raw, err := mappedRawValue(field, values[i+1])
			if err != nil {
				return out, err
			}
			if field.DataType == "timestamp" {
				v, err := typedValue(field, raw)
				if err != nil {
					return out, err
				}
				raw, _ = json.Marshal(v)
			}
			data[i+1] = raw
		}
		if err := budget.add(data); err != nil {
			return out, crossRowBudgetError()
		}
		out.values[id] = data
	}
	if err := rows.Err(); err != nil {
		return out, problem(503, "source_query_failed", "跨源关联对象读取中断")
	}
	return out, nil
}

func expandCrossRows(paths [][]string, from int, edges *crossSourceEdges, target crossRowRole, left bool, limit int) ([][]string, error) {
	byRoot := map[string][]string{}
	for id := range target.values {
		for _, root := range edges.byNeighbor[id] {
			byRoot[root] = append(byRoot[root], id)
		}
	}
	next := [][]string{}
	for _, path := range paths {
		targets := byRoot[path[from]]
		if len(targets) == 0 && left {
			targets = []string{""}
		}
		if len(next)+len(targets) > limit {
			return nil, crossRowBudgetError()
		}
		for _, id := range targets {
			next = append(next, append(slices.Clone(path), id))
		}
	}
	return next, nil
}

// Never use nil for an empty candidate set: nil selects all authorized roots
// on the first LEFT join. Only read neighbors of a surviving path.
func crossRowNeighborKeys(paths [][]string, from int, edges *crossSourceEdges) []any {
	roots := make(map[string]bool, len(paths))
	for _, path := range paths {
		roots[path[from]] = true
	}
	keys := []any{}
	for id, origins := range edges.byNeighbor {
		for _, origin := range origins {
			if roots[origin] {
				keys = append(keys, edges.neighborArgs[id])
				break
			}
		}
	}
	return keys
}

func crossRowInput(ctx context.Context, plan *rowQueryPlan, tenant string, needed map[string]bool, pathLimit int) (string, string, error) {
	roles := make([]crossRowRole, len(plan.nodes))
	positions := map[string]int{plan.nodes[0].node.ID: 0}
	var paths [][]string
	budget := &jsonBudget{remaining: c.MaxDataResponseBytes}
	for i, edge := range plan.edges {
		from := positions[edge.join.From]
		// Later joins only need edges from a surviving non-null role. An
		// empty slice selects no edges, whereas nil leaves the first hop unfiltered.
		var rootKeys []any
		if i > 0 {
			roots := make(map[string]any)
			for _, path := range paths {
				id := path[from]
				if id != "" && roots[id] == nil {
					key, err := crossSourceEdgeKey(plan.nodes[from].table, id)
					if err != nil {
						return "", "", err
					}
					roots[id] = key
				}
			}
			rootKeys = slices.AppendSeq([]any{}, maps.Values(roots))
		}
		keys, err := crossRowEdges(ctx, tenant, edge, rootKeys)
		if err != nil {
			return "", "", err
		}
		if i == 0 {
			var rootKeys []any
			if edge.join.Type != "left" {
				rootKeys = slices.AppendSeq([]any{}, maps.Values(keys.rootArgs))
			}
			roles[0], err = readCrossRowRole(ctx, plan.nodes[0], tenant, rootKeys, needed, budget)
			if err != nil {
				return "", "", err
			}
			for id := range roles[0].values {
				paths = append(paths, []string{id})
			}
		}
		roles[i+1], err = readCrossRowRole(ctx, plan.nodes[i+1], tenant, crossRowNeighborKeys(paths, from, keys), needed, budget)
		if err != nil {
			return "", "", err
		}
		paths, err = expandCrossRows(paths, from, keys, roles[i+1], edge.join.Type == "left", pathLimit)
		if err != nil {
			return "", "", err
		}
		positions[edge.join.To] = i + 1
	}
	slices.SortFunc(paths, slices.Compare[[]string])
	columns := []string{}
	addColumn := func(name string, field c.Property, key bool) error {
		kind, err := crossRowSQLType(plan.driver, field, key)
		if err != nil {
			return err
		}
		columns = append(columns, fmt.Sprintf("%s %s PATH '$[%d]' ERROR ON ERROR", quote(name), kind, len(columns)))
		return nil
	}
	for i, role := range roles {
		node := plan.nodes[i]
		if err := addColumn(node.node.ID+"_id", mappedKeyProperty(node.table), true); err != nil {
			return "", "", err
		}
		for _, field := range role.fields {
			if err := addColumn(node.node.ID+"_"+columnName(field.ID), field, false); err != nil {
				return "", "", err
			}
		}
	}
	flat := make([][]json.RawMessage, 0, len(paths))
	for _, path := range paths {
		record := make([]json.RawMessage, 0, len(columns))
		for i, id := range path {
			if id == "" {
				record = append(record, make([]json.RawMessage, 1+len(roles[i].fields))...)
			} else {
				record = append(record, roles[i].values[id]...)
			}
		}
		flat = append(flat, record)
	}
	payload, err := encodeBudgetedJSON(flat)
	if err != nil {
		return "", "", crossRowBudgetError()
	}
	input := "?"
	if plan.driver == "postgresql" {
		input = "CAST(? AS jsonb)"
	}
	return "WITH af_rows AS (SELECT * FROM JSON_TABLE(" + input + ", '$[*]' COLUMNS (" + strings.Join(columns, ",") + ")) AS af_input) ", string(payload), nil
}

func crossRowSQLType(driver string, field c.Property, key bool) (string, error) {
	if driver == "postgresql" {
		// Keys have already passed canonicalLinkUUID. Ordinary UUID fields
		// from MySQL may use mixed case. Preserve their exact text in groups.
		if !key && field.DataType == "uuid" {
			return "varchar(36)", nil
		}
		// Typed columns parse the original int64 and decimal strings directly.
		return mappedType(driver, field)
	}
	kind, err := sqlType(field)
	switch field.DataType {
	case "string", "text", "longtext":
		kind += " CHARACTER SET utf8mb4"
	}
	return kind, err
}

func compileCrossSourceRows(ctx context.Context, plan *rowQueryPlan, p c.Principal, q c.QuerySpec, secret string) (rowCompiledQuery, error) {
	// Validate every field before reading business data. The second compilation
	// can verify a continuation only after its authorized input is known.
	first := q
	first.Page.Cursor = ""
	compiled, err := compileRowStatement(plan, p, first, secret)
	if err != nil {
		return compiled, err
	}
	pathLimit := crossSourceLinkKeyLimit
	if q.Aggregate != nil {
		pathLimit = maxCrossSourceAggregatePaths
	}
	prefix, payload, err := crossRowInput(ctx, plan, p.TenantID, compiled.needed, pathLimit)
	if err != nil {
		return compiled, err
	}
	bound := *plan
	bound.physical = digest([]any{plan.physical, sha256.Sum256([]byte(payload))})
	compiled, err = compileRowStatement(&bound, p, q, secret)
	if err != nil {
		return compiled, err
	}
	compiled.SQL = plan.bind(prefix + compiled.SQL)
	compiled.Args = append([]any{payload}, compiled.Args...)
	return compiled, nil
}
