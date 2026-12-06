package data

import (
	"context"
	"slices"
	"strconv"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const crossSourceLinkKeyLimit = 1000

func crossSourceLinkPredicate(ctx context.Context, tenant string, plan *linkPlan, via *c.LinkTraversal, origin, target *mappedTable) (sqlPredicate, []int64, error) {
	anchor, err := mappedKeyArgument(origin, via.InstanceID)
	if err != nil {
		return sqlPredicate{}, nil, err
	}
	binding, edge := plan.definition.Link.StorageBinding, plan.junction
	from, to := binding.SourceColumn, binding.TargetColumn
	if via.Direction == "in" {
		from, to = to, from
	}
	where := edge.quoted(from) + "=?"
	args := []any{anchor}
	if edge.tenantColumn != "" {
		column := linkExactColumn(edge, edge.quoted(edge.tenantColumn), c.SourceColumn{DataType: "string"})
		where += " AND " + column + "=" + sourceExactStringParameter(edge)
		args = append(args, tenant)
	}
	statement := "SELECT " + edge.quoted(to) + " FROM " + edge.qualified() + " WHERE " + where +
		" LIMIT " + strconv.Itoa(crossSourceLinkKeyLimit+1)
	rows, err := edge.db.QueryContext(ctx, sourceBind(edge.source.Driver, statement), args...)
	if err != nil {
		return sqlPredicate{}, nil, problem(503, "source_query_failed", "跨源关系读取失败")
	}
	defer rows.Close()
	keys := []int64{}
	for rows.Next() {
		if len(keys) == crossSourceLinkKeyLimit {
			return sqlPredicate{}, nil, problem(422, "cross_source_link_budget", "关联端键超过跨源查询预算")
		}
		var key int64
		if err := rows.Scan(&key); err != nil {
			return sqlPredicate{}, nil, problem(409, "source_drift", "关系端点键不符合声明类型")
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return sqlPredicate{}, nil, problem(503, "source_query_failed", "跨源关系读取失败")
	}
	if len(keys) == 0 {
		return sqlPredicate{SQL: "1=0"}, keys, nil
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	column, mark := mappedKeySQL(target)
	marks := make([]string, len(keys))
	params := make([]any, len(keys))
	for i, key := range keys {
		marks[i], params[i] = mark, key
	}
	return sqlPredicate{SQL: column + " IN (" + strings.Join(marks, ",") + ")", Args: params}, keys, nil
}
