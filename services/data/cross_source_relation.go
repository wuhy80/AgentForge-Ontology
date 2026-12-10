package data

import (
	"context"
	"maps"
	"slices"
	"strconv"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Read the complete tenant edge set within budget before evaluating absence.
// The remote read returns only IDs that pass both the user's and the policy's filters.
func crossSourceRelationPredicate(ctx context.Context, plan *relationFilterPlan, filter *c.RelationFilter) (sqlPredicate, error) {
	physical := plan.linkPlan
	rootTables, neighbors := physical.sourceTables, physical.targetTables
	b := physical.definition.Link.StorageBinding
	rootColumn, neighborColumn := b.SourceColumn, b.TargetColumn
	if filter.Direction == "in" {
		rootTables, neighbors = neighbors, rootTables
		rootColumn, neighborColumn = neighborColumn, rootColumn
	}
	root, neighbor, edge := rootTables[0], neighbors[0], physical.junction
	tenant := physical.definition.TenantID
	edges, err := readCrossSourceEdges(ctx, tenant, edge, root, neighbor, rootColumn, neighborColumn, nil)
	if err != nil {
		return sqlPredicate{}, err
	}
	compiler := expressionCompiler{schema: plan.neighbor.Definition.Schema, allowed: []string{"*"}, column: mappedFilterColumn(neighbors), parameter: mappedParameter(neighbor.source.Driver)}
	auth, args, err := compiler.compile(plan.neighborDecision.RowFilter, 0)
	if err != nil {
		return sqlPredicate{}, err
	}
	condition, args, err := appendLinkFilter(compiler, plan.neighborDecision, filter.Where, auth, args)
	if err != nil {
		return sqlPredicate{}, err
	}
	keys := crossSourceKeyPredicate(neighbor, slices.Collect(maps.Values(edges.neighborArgs)))
	scope := crossSourceTenantPredicate(neighbor, tenant)
	statement := "SELECT " + neighbor.quoted(neighbor.keyColumn) + " FROM " + neighbor.qualified() + " WHERE (" + condition + ") AND " + scope.SQL + " AND " + keys.SQL
	args = append(args, scope.Args...)
	visible, err := neighbor.db.QueryContext(ctx, sourceBind(neighbor.source.Driver, statement), append(args, keys.Args...)...)
	if err != nil {
		return sqlPredicate{}, problem(503, "source_query_failed", "无法读取已授权关联端")
	}
	defer visible.Close()
	matched := map[string]bool{}
	for visible.Next() {
		var id string
		if err := visible.Scan(&id); err != nil {
			return sqlPredicate{}, problem(409, "source_drift", "无法读取关联端主键")
		}
		for _, rootID := range edges.byNeighbor[id] {
			matched[rootID] = true
		}
	}
	if err := visible.Err(); err != nil {
		return sqlPredicate{}, problem(503, "source_query_failed", "无法读取已授权关联端")
	}
	// Stable ordering also binds the matched root set into continuation cursors.
	keysForRoot := make([]any, 0, len(matched))
	for _, id := range slices.Sorted(maps.Keys(matched)) {
		keysForRoot = append(keysForRoot, edges.rootArgs[id])
	}
	return crossSourceKeyPredicate(root, keysForRoot), nil
}

type crossSourceEdges struct {
	byNeighbor   map[string][]string
	neighborArgs map[string]any
	rootArgs     map[string]any
}

func readCrossSourceEdges(ctx context.Context, tenant string, edge, root, neighbor *mappedTable, rootColumn, neighborColumn string, rootKeys []any) (*crossSourceEdges, error) {
	scope := crossSourceTenantPredicate(edge, tenant)
	if rootKeys != nil {
		selected := crossSourceColumnKeys(edge, rootColumn, mappedKeyProperty(root).DataType, rootKeys)
		scope.SQL += " AND " + selected.SQL
		scope.Args = append(scope.Args, selected.Args...)
	}
	// A nullable foreign key represents absence, and consumes no edge budget.
	for _, name := range []string{rootColumn, neighborColumn} {
		if col, _ := edge.column(name); col.Nullable {
			scope.SQL += " AND " + edge.quoted(name) + " IS NOT NULL"
		}
	}
	statement := "SELECT " + edge.quoted(rootColumn) + "," + edge.quoted(neighborColumn) + " FROM " + edge.qualified() +
		" WHERE " + scope.SQL + " LIMIT " + strconv.Itoa(crossSourceLinkKeyLimit+1)
	rows, err := edge.db.QueryContext(ctx, sourceBind(edge.source.Driver, statement), scope.Args...)
	if err != nil {
		return nil, problem(503, "source_query_failed", "跨源关系读取失败")
	}
	defer rows.Close()
	out := &crossSourceEdges{byNeighbor: map[string][]string{}, neighborArgs: map[string]any{}, rootArgs: map[string]any{}}
	for count := 0; rows.Next(); count++ {
		if count == crossSourceLinkKeyLimit {
			return nil, problem(422, "cross_source_link_budget", "匹配关系数超过跨源查询预算")
		}
		var rootID, neighborID string
		if err := rows.Scan(&rootID, &neighborID); err != nil {
			return nil, problem(409, "source_drift", "关系端点键不符合声明类型")
		}
		rootArg, err := crossSourceEdgeKey(root, rootID)
		if err != nil {
			return nil, err
		}
		neighborArg, err := crossSourceEdgeKey(neighbor, neighborID)
		if err != nil {
			return nil, err
		}
		out.neighborArgs[neighborID] = neighborArg
		out.byNeighbor[neighborID] = append(out.byNeighbor[neighborID], rootID)
		out.rootArgs[rootID] = rootArg
	}
	if err := rows.Err(); err != nil {
		return nil, problem(503, "source_query_failed", "跨源关系读取失败")
	}
	return out, nil
}

func crossSourceEdgeKey(table *mappedTable, id string) (any, error) {
	key, err := mappedKeyArgument(table, id)
	if err != nil || (mappedKeyProperty(table).DataType == "uuid" && !canonicalLinkUUID(id)) {
		return nil, problem(409, "source_drift", "关系端点键不符合声明类型")
	}
	return key, nil
}
