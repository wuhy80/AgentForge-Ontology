package data

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const crossSourceLinkKeyLimit = 1000

func crossSourceKeyCompatible(kind, driver string, column c.SourceColumn) bool {
	switch kind {
	case "int64":
		return column.DataType == "int64"
	case "uuid":
		if driver == "mysql" {
			return column.DataType == "string" && column.MaxLength == 36
		}
		return driver == "postgresql" && column.DataType == "uuid"
	}
	return false
}

func canonicalLinkUUID(s string) bool {
	return uuidPattern.MatchString(s) && strings.ToLower(s) == s
}

func crossSourceLinkPredicate(ctx context.Context, tenant string, plan *linkPlan, via *c.LinkTraversal, origin, target *mappedTable) (sqlPredicate, []any, error) {
	anchor, err := mappedKeyArgument(origin, via.InstanceID)
	if err != nil {
		return sqlPredicate{}, nil, err
	}
	binding, edge := plan.definition.Link.StorageBinding, plan.junction
	from, to := binding.SourceColumn, binding.TargetColumn
	if via.Direction == "in" {
		from, to = to, from
	}
	mark := "?"
	if mappedKeyProperty(origin).DataType == "uuid" && edge.source.Driver == "mysql" {
		mark = "BINARY ?"
	}
	where := edge.quoted(from) + "=" + mark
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
	var keys []any
	if mappedKeyProperty(target).DataType == "uuid" {
		keys, err = readCrossSourceKeys[string](rows)
	} else {
		keys, err = readCrossSourceKeys[int64](rows)
	}
	if err != nil {
		return sqlPredicate{}, nil, err
	}
	if len(keys) == 0 {
		return sqlPredicate{SQL: "1=0"}, keys, nil
	}
	column, mark := mappedKeySQL(target)
	marks := strings.TrimSuffix(strings.Repeat(mark+",", len(keys)), ",")
	return sqlPredicate{SQL: column + " IN (" + marks + ")", Args: keys}, keys, nil
}

func readCrossSourceKeys[T int64 | string](rows *sql.Rows) ([]any, error) {
	var keys []T
	for rows.Next() {
		if len(keys) == crossSourceLinkKeyLimit {
			return nil, problem(422, "cross_source_link_budget", "关联端键超过跨源查询预算")
		}
		var key T
		if err := rows.Scan(&key); err != nil {
			return nil, problem(409, "source_drift", "关系端点键不符合声明类型")
		}
		if id, ok := any(key).(string); ok && !canonicalLinkUUID(id) {
			return nil, problem(409, "source_drift", "关系端点键未使用规范小写 UUID")
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, problem(503, "source_query_failed", "跨源关系读取失败")
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	params := make([]any, len(keys))
	for i, key := range keys {
		params[i] = key
	}
	return params, nil
}
