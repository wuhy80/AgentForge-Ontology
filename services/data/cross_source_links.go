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

func crossSourceTenantPredicate(table *mappedTable, tenant string) sqlPredicate {
	if table.tenantColumn == "" {
		return sqlPredicate{SQL: "1=1"}
	}
	// Let the source use its composite index, then exclude collation-equivalent
	// tenants with the exact comparison used by all mapped reads.
	column := table.quoted(table.tenantColumn)
	return sqlPredicate{SQL: column + "=? AND " + sourceExactStringColumn(table, table.tenantColumn) + "=" + sourceExactStringParameter(table), Args: []any{tenant, tenant}}
}

func crossSourceKeyPredicate(table *mappedTable, keys []any) sqlPredicate {
	return crossSourceColumnKeys(table, table.keyColumn, mappedKeyProperty(table).DataType, keys)
}

func crossSourceColumnKeys(table *mappedTable, name, kind string, keys []any) sqlPredicate {
	if len(keys) == 0 {
		return sqlPredicate{SQL: "1=0"}
	}
	column := table.quoted(name)
	mark := crossSourceKeyParameter(table.source.Driver, kind)
	marks := strings.TrimSuffix(strings.Repeat(mark+",", len(keys)), ",")
	return sqlPredicate{SQL: column + " IN (" + marks + ")", Args: keys}
}

func crossSourceKeyParameter(driver, kind string) string {
	if driver == "postgresql" {
		if kind == "uuid" {
			return "CAST(? AS uuid)"
		}
		return "CAST(? AS bigint)"
	}
	if kind == "uuid" {
		return "BINARY ?"
	}
	return "?"
}

func (h *handler) recheckCrossSourceLink(ctx context.Context, tenant string, plan *linkPlan) error {
	current := map[string]string{}
	for _, tables := range [][]*mappedTable{plan.sourceTables, plan.targetTables} {
		for _, table := range tables {
			etag, loaded := current[table.source.ID]
			if !loaded {
				latest, _, err := h.loadSource(ctx, tenant, table.source.ID)
				if err != nil {
					return err
				}
				if latest.Enabled {
					etag = latest.ETag
				}
				current[table.source.ID] = etag
			}
			if etag == "" || etag != table.source.ETag {
				return problem(409, "source_changed", "关联数据源配置已改变，请重新查询")
			}
		}
	}
	return nil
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
	mark := crossSourceKeyParameter(edge.source.Driver, mappedKeyProperty(origin).DataType)
	scope := crossSourceTenantPredicate(edge, tenant)
	args := append(scope.Args, anchor)
	statement := "SELECT " + edge.quoted(to) + " FROM " + edge.qualified() + " WHERE " + scope.SQL + " AND " + edge.quoted(from) + "=" + mark +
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
	return crossSourceKeyPredicate(target, keys), keys, nil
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
