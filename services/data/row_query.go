package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const maxRowQueryJoins = 4

type rowQueryNode struct {
	node                         c.RowQueryNode
	current                      c.CurrentDefinition
	definitionDecision, decision c.Decision
	table                        *mappedTable
}

// mappedTable.managed describes forward DDL ownership, which also applies to
// schema_2_db tables in explicit sources. Only an absent source binding selects
// the platform database, generated column names and platform instance IDs.
func (n rowQueryNode) platformStorage() bool {
	return n.current.Definition.Schema.StorageBinding == nil
}

type rowQueryEdge struct {
	join                         c.RowQueryJoin
	current                      c.CurrentDefinition
	definitionDecision, decision c.Decision
	plan                         *linkPlan
}
type rowQueryPlan struct {
	nodes                                []rowQueryNode
	edges                                []rowQueryEdge
	physicalLinks                        map[[2]string]*linkPlan // request-local (Link ID, current ETag)
	driver                               string
	federated                            bool
	definitions, authorization, physical string
}

func (p *rowQueryPlan) close() {
	for _, link := range p.physicalLinks {
		link.close()
	}
}

// Both managed joins and bounded cross-source queries finish on the platform.
// A single external source always executes its own SQL, even on the same driver.
func (p *rowQueryPlan) platformPostgres() bool {
	return p.driver == "postgresql" && (p.federated || p.nodes[0].platformStorage())
}

func (p *rowQueryPlan) bind(statement string) string {
	if p.platformPostgres() {
		return managedSQL(statement, true)
	}
	// External identifiers have already been quoted for their own catalog.
	return sourceBind(p.driver, statement)
}

func validateRowQueryShape(q c.QuerySpec) error {
	if q.Rows == nil || q.Via != nil || len(q.Rows.Joins) < 1 || len(q.Rows.Joins) > maxRowQueryJoins || len(q.Rows.Nodes) != len(q.Rows.Joins)+1 {
		return problem(422, "invalid_row_query", "关联行查询需要1到4条INNER Link和对应对象节点，不能混用固定实例导航")
	}
	if q.Page.Limit < 1 || q.Page.Limit > 100 || (q.Aggregate == nil && len(q.Select) < 1) || len(q.Select) > 100 || len(q.OrderBy) > 1 {
		return problem(422, "budget_exceeded", "需显式投影、每页1..100行且至多一个排序字段")
	}
	if q.Aggregate != nil {
		if _, err := rowCountFields(q); err != nil {
			return err
		}
	}
	aliases := map[string]bool{}
	for i, node := range q.Rows.Nodes {
		alias := nameKey(node.Alias)
		if node.ID != fmt.Sprintf("n%d", i) || !uuidPattern.MatchString(node.SchemaID) || alias == "" || utf8.RuneCountInString(node.Alias) > 128 || strings.IndexFunc(node.Alias, unicode.IsControl) >= 0 || aliases[alias] {
			return problem(422, "invalid_row_query", "对象节点须依次为n0..n4，具有稳定Schema标识及不重复的有效别名")
		}
		aliases[alias] = true
	}
	for i, join := range q.Rows.Joins {
		if join.Type != "" && join.Type != "left" {
			return problem(422, "unsupported_row_join", "关联类型必须是 INNER 或 LEFT")
		}
		validFrom := false
		for j := 0; j <= i; j++ {
			validFrom = validFrom || join.From == q.Rows.Nodes[j].ID
		}
		if !validFrom || join.To != q.Rows.Nodes[i+1].ID || !uuidPattern.MatchString(join.LinkID) || (join.Direction != "out" && join.Direction != "in") {
			return problem(422, "invalid_row_query", "每个INNER Link须从已有节点按明确方向关联一个新节点")
		}
	}
	return nil
}

func leftRowTarget(plan *rowQueryPlan, node string) bool {
	for _, edge := range plan.edges {
		if edge.join.To == node {
			return edge.join.Type == "left"
		}
	}
	return false
}

func (h *handler) planRowQuery(ctx context.Context, p c.Principal, q c.QuerySpec) (*rowQueryPlan, error) {
	if err := validateRowQueryShape(q); err != nil {
		return nil, err
	}
	postgres := h.platformPostgres()
	if q.IncludeSubtypes {
		return nil, problem(422, "unsupported", "关联行查询不能同时展开子类型")
	}
	root, err := h.resolve(ctx, p, q.From)
	if err != nil {
		return nil, err
	}
	if root.Definition.ID != q.Rows.Nodes[0].SchemaID {
		return nil, problem(422, "invalid_row_query", "关联行根节点与FROM模型不一致")
	}
	plan := &rowQueryPlan{driver: "mysql", physicalLinks: make(map[[2]string]*linkPlan)}
	if postgres {
		plan.driver = "postgresql"
	}
	fail := func(err error) (*rowQueryPlan, error) { plan.close(); return nil, err }
	for i, node := range q.Rows.Nodes {
		current := root
		if i > 0 {
			current, err = h.current(ctx, p.TenantID, node.SchemaID)
			if err != nil {
				return fail(err)
			}
		}
		if current.Definition.ID != node.SchemaID {
			return fail(problem(503, "metadata_unavailable", "对象定义的权威标识不一致"))
		}
		if err = h.validateQuerySchema(current.Definition); err != nil {
			return fail(err)
		}

		definitionDecision, e := h.authorize(ctx, p, "definition.read", node.SchemaID)
		if e != nil {
			return fail(e)
		}
		if definitionDecision.RowFilter != nil || definitionDecision.NewRowFilter != nil {
			return fail(problem(422, "unsupported_authorization", "定义发现不支持行条件授权"))
		}
		decision, e := h.authorize(ctx, p, "instance.query", node.SchemaID)
		if e != nil {
			return fail(e)
		}
		plan.nodes = append(plan.nodes, rowQueryNode{node: node, current: current, definitionDecision: definitionDecision, decision: decision})
	}
	for i, join := range q.Rows.Joins {
		current, e := h.currentLink(ctx, p, join.LinkID)
		if e != nil {
			return fail(e)
		}
		definitionDecision, e := h.authorizeKind(ctx, p, "definition.read", join.LinkID, c.KindLink)
		if e != nil {
			return fail(e)
		}
		if definitionDecision.RowFilter != nil || definitionDecision.NewRowFilter != nil {
			return fail(problem(422, "unsupported_authorization", "关系定义发现不支持行条件授权"))
		}
		decision, e := h.authorizeLink(ctx, p, "link.query", join.LinkID)
		if e != nil {
			return fail(e)
		}
		key := [2]string{join.LinkID, current.ETag}
		physical := plan.physicalLinks[key]
		if physical == nil {
			physical, e = h.planLink(ctx, current.Definition)
			if e != nil {
				return fail(e)
			}
			plan.physicalLinks[key] = physical
		}
		plan.edges = append(plan.edges, rowQueryEdge{join: join, current: current, definitionDecision: definitionDecision, decision: decision, plan: physical})
		fromIndex := 0
		for j := range plan.nodes {
			if plan.nodes[j].node.ID == join.From {
				fromIndex = j
				break
			}
		}
		origin, target, e := linkDirection(physical, join.Direction)
		if e != nil {
			return fail(e)
		}
		if origin.Definition.ID != plan.nodes[fromIndex].node.SchemaID || target.Definition.ID != plan.nodes[i+1].node.SchemaID {
			return fail(problem(422, "invalid_link_endpoint", "关联方向或关系端点与对象节点不一致"))
		}
		if origin.ETag != plan.nodes[fromIndex].current.ETag || target.ETag != plan.nodes[i+1].current.ETag || c.EnumContextDigest(origin.Definition) != c.EnumContextDigest(plan.nodes[fromIndex].current.Definition) || c.EnumContextDigest(target.Definition) != c.EnumContextDigest(plan.nodes[i+1].current.Definition) {
			return fail(problem(409, "definition_changed", "关联对象定义已经改变，请重新查询"))
		}
		if current.Definition.Link.StorageBinding.Mode == "managed" {
			for _, index := range []int{fromIndex, i + 1} {
				if plan.nodes[index].table == nil {
					plan.nodes[index].table = &mappedTable{managed: true, source: c.DataSource{Driver: plan.driver}, name: tableName(plan.nodes[index].node.SchemaID), keyColumn: "id", tenantColumn: "tenant_id"}
				}
			}
		} else {
			fromTables, toTables := physical.sourceTables, physical.targetTables
			if join.Direction == "in" {
				fromTables, toTables = toTables, fromTables
			}
			if plan.nodes[fromIndex].table == nil {
				plan.nodes[fromIndex].table = fromTables[0]
			}
			plan.nodes[i+1].table = toTables[0]
		}
	}
	if err := plan.finalize(); err != nil {
		return fail(err)
	}
	return plan, nil
}

// Start with the platform driver. Only a single-source query runs directly
// on its source. Bind the execution dialect together with the physical plan.
func (plan *rowQueryPlan) finalize() error {
	primary := plan.nodes[0].table
	plan.federated = false
	for _, node := range plan.nodes {
		if node.table == nil || node.platformStorage() != plan.nodes[0].platformStorage() {
			return problem(422, "cross_source_link_unsupported", "关联路径不能混用平台存储与外部映射")
		}
		if node.table.source.ID != primary.source.ID {
			plan.federated = true
		} else if node.table.source.ETag != primary.source.ETag || node.table.source.Database != primary.source.Database || node.table.source.Driver != primary.source.Driver {
			return problem(409, "source_changed", "关联数据源配置已改变，请重新查询")
		}
	}
	if !plan.federated {
		plan.driver = primary.source.Driver
	}
	definitions, authorization, physical := []any{}, []any{}, []string{}
	if plan.platformPostgres() {
		// Keep existing MySQL fingerprints and distinguish the new platform.
		physical = append(physical, plan.driver)
	}
	for _, node := range plan.nodes {
		definitions = append(definitions, node.current.Definition.ID+node.current.ETag+c.EnumContextDigest(node.current.Definition))
		authorization = append(authorization, node.definitionDecision, node.decision)
	}
	for _, edge := range plan.edges {
		definitions = append(definitions, edge.current.Definition.ID+edge.current.ETag)
		authorization = append(authorization, edge.definitionDecision, edge.decision)
		for _, table := range append(append([]*mappedTable{}, edge.plan.sourceTables...), edge.plan.targetTables...) {
			physical = append(physical, table.locator()+table.source.ETag+table.catalog.Signature+sourceVersionSignature(table.source))
		}
		if edge.plan.junction != nil {
			physical = append(physical, edge.plan.junction.locator()+edge.plan.junction.catalog.Signature+sourceVersionSignature(edge.plan.junction.source))
		}
	}
	plan.definitions, plan.authorization, plan.physical = digest(definitions), digest(authorization), digest(physical)
	return nil
}

func rowNodeByID(plan *rowQueryPlan, id string) *rowQueryNode {
	for i := range plan.nodes {
		if plan.nodes[i].node.ID == id {
			return &plan.nodes[i]
		}
	}
	return nil
}
func rowTableSQL(node rowQueryNode) string {
	if node.platformStorage() {
		return quote(node.table.name)
	}
	return node.table.qualified()
}

func rowQuerySelect(driver string) string {
	if driver == "mysql" {
		// Bound the statement on the server as well as the client. Closing
		// the client connection can leave a MySQL join running after HTTP 504.
		return "SELECT /*+ MAX_EXECUTION_TIME(10000) */ "
	}
	return "SELECT "
}
func rowColumn(node rowQueryNode, column string) string {
	return node.table.quoted(node.node.ID) + "." + node.table.quoted(column)
}
func (plan *rowQueryPlan) rowIDColumn(node rowQueryNode) string {
	if plan.federated {
		return quote(node.node.ID + "_id")
	}
	return rowColumn(node, node.table.keyColumn)
}
func (plan *rowQueryPlan) rowKey(node rowQueryNode) (string, string) {
	column := plan.rowIDColumn(node)
	if plan.federated {
		kind := mappedKeyProperty(node.table).DataType
		if plan.driver == "mysql" && kind == "uuid" {
			column = "BINARY " + column
		}
		return column, crossSourceKeyParameter(plan.driver, kind)
	}
	if node.platformStorage() {
		return column, "?"
	}
	key, _ := node.table.column(node.table.keyColumn)
	if sourceKeyType(key) == "string" {
		return linkExactColumn(node.table, column, key), sourceExactStringParameter(node.table)
	}
	if node.table.source.Driver == "postgresql" {
		return "CAST(" + column + " AS bigint)", "CAST(? AS bigint)"
	}
	return column, "?"
}
func (plan *rowQueryPlan) rowFieldColumn(node rowQueryNode, property c.Property, comparison bool) (string, error) {
	if property.Calculation != nil {
		return "", problem(422, "unsupported_calculation", "关联查询暂不支持计算属性")
	}
	if !primarySQLProperty(node.current.Definition, property) {
		return "", problem(422, "row_projection_unsupported", "关联行查询当前只支持各对象的主表属性；跨表或跨源属性须单模型读取")
	}
	var result string
	switch {
	case plan.federated:
		result = quote(node.node.ID + "_" + columnName(property.ID))
	case node.platformStorage():
		result = rowColumn(node, columnName(property.ID))
	default:
		result = rowColumn(node, property.Mapping.Column)
	}
	if plan.driver == "sqlite" {
		if !comparison && property.DataType == "text" {
			result = sqliteBoundedText(result)
		}
		return result, nil
	}
	if comparison && (property.DataType == "string" || property.DataType == "text" || property.DataType == "longtext" || property.DataType == "uuid") {
		if plan.driver == "mysql" {
			result = "BINARY " + result
		} else {
			result = "CAST(" + result + " AS text) COLLATE \"C\""
		}
	}
	return result, nil
}

// Bind each JSONB key once, even if projection, filters and the cursor reuse
// it. Only generated aliases appear in the expressions. The single-row key
// projection precedes all JOIN arguments and never changes LEFT cardinality.
type postgresRowEdgeKeys []string

func (keys *postgresRowEdgeKeys) column(field c.Property, comparison bool) (string, error) {
	alias, id, _ := strings.Cut(field.ID, ".")
	if len(alias) != 3 || !strings.HasPrefix(alias, "en") || alias[2] < '1' || alias[2] > '4' || !uuidPattern.MatchString(id) {
		return "", problem(422, "unknown_field", "无效的关系属性标识")
	}
	i := slices.Index(*keys, id)
	if i < 0 {
		i = len(*keys)
		*keys = append(*keys, id)
	}
	value := "(" + quote(alias) + ".`edge_values` ->> af_keys.k" + strconv.Itoa(i) + ")"
	switch field.DataType {
	case "boolean":
		return "CAST(" + value + " AS boolean)", nil
	case "string":
		return value + ` COLLATE "C"`, nil
	case "int64":
		if comparison {
			return "CAST(" + value + " AS bigint)", nil
		}
	case "decimal":
		if comparison {
			return "CAST(" + value + " AS numeric(38,12))", nil
		}
	default:
		return "", problem(422, "unknown_field", "关系属性类型不支持")
	}
	// The stored numeric strings retain the original decimal scale.
	return value, nil
}

type rowCompiledQuery struct {
	needed             map[string]bool
	SQL                string
	Args               []any
	Fields, ScanFields []c.Property
	Sort               *c.Property
	Fingerprint        string
	Limit              int
	Offset             int
}
type rowCursorValues struct {
	Keys []string        `json:"keys"`
	Sort json.RawMessage `json:"sort,omitempty"`
}

func rowKeyArguments(plan *rowQueryPlan, keys []string) ([]any, error) {
	if len(keys) != len(plan.nodes) {
		return nil, problem(422, "invalid_cursor", "关联游标的对象身份数量不匹配")
	}
	args := []any{}
	for i, node := range plan.nodes {
		if keys[i] == "" && leftRowTarget(plan, node.node.ID) {
			args = append(args, nil)
			continue
		}
		if node.platformStorage() {
			if !uuidPattern.MatchString(keys[i]) {
				return nil, problem(422, "invalid_cursor", "关联游标对象标识不合法")
			}
			args = append(args, keys[i])
		} else {
			arg, err := mappedKeyArgument(node.table, keys[i])
			if err != nil {
				return nil, problem(422, "invalid_cursor", "关联游标主键不合法")
			}
			args = append(args, arg)
		}
	}
	return args, nil
}
func rowKeysAfter(plan *rowQueryPlan, keyArgs []any) (string, []any) {
	parts, args := []string{}, []any{}
	for i, node := range plan.nodes {
		terms := []string{}
		for j := 0; j < i; j++ {
			column, mark := plan.rowKey(plan.nodes[j])
			if keyArgs[j] == nil {
				terms = append(terms, column+" IS NULL")
				continue
			}
			terms = append(terms, column+"="+mark)
			args = append(args, keyArgs[j])
		}
		column, mark := plan.rowKey(node)
		if keyArgs[i] == nil {
			terms = append(terms, column+" IS NOT NULL")
		} else {
			terms = append(terms, column+">"+mark)
			args = append(args, keyArgs[i])
		}
		parts = append(parts, "("+strings.Join(terms, " AND ")+")")
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

func rowQueryFrom(plan *rowQueryPlan, p c.Principal, aggregate bool, asOf string, conditions []string, args []any) (string, []string, []any, error) {
	if plan.federated {
		return "af_rows", conditions, args, nil
	}
	type joinPredicate struct {
		conditions []string
		args       []any
	}
	right := make(map[string]*joinPredicate)
	var joinArgs []any
	for _, node := range plan.nodes {
		nodeConditions, nodeArgs := &conditions, &args
		if leftRowTarget(plan, node.node.ID) {
			predicate := &joinPredicate{}
			right[node.node.ID] = predicate
			nodeConditions, nodeArgs = &predicate.conditions, &predicate.args
		}
		if node.table.tenantColumn != "" {
			column := rowColumn(node, node.table.tenantColumn)
			mark := "?"
			if !node.platformStorage() {
				column = linkExactColumn(node.table, column, c.SourceColumn{DataType: "string"})
				mark = sourceExactStringParameter(node.table)
			}
			*nodeConditions = append(*nodeConditions, column+"="+mark)
			*nodeArgs = append(*nodeArgs, p.TenantID)
		}
		authCompiler := expressionCompiler{schema: node.current.Definition.Schema, allowed: []string{"*"}, column: func(property c.Property) (string, error) { return plan.rowFieldColumn(node, property, true) }, parameter: mappedParameter(plan.driver)}
		condition, authArgs, e := authCompiler.compile(node.decision.RowFilter, 0)
		if e != nil {
			return "", nil, nil, e
		}
		*nodeConditions = append(*nodeConditions, "("+condition+")")
		*nodeArgs = append(*nodeArgs, authArgs...)
	}
	from := rowTableSQL(plan.nodes[0]) + " AS " + plan.nodes[0].table.quoted(plan.nodes[0].node.ID)
	for _, edge := range plan.edges {
		origin, target := *rowNodeByID(plan, edge.join.From), *rowNodeByID(plan, edge.join.To)
		originKey, _ := plan.rowKey(origin)
		targetKey, _ := plan.rowKey(target)
		binding := edge.current.Definition.Link.StorageBinding
		if binding.Mode == "managed" || binding.Mode == "junction" {
			edgeAlias := "e" + target.node.ID
			fromColumn, toColumn := "source_id", "target_id"
			tableName := quote(linkTableName(edge.current.Definition.ID))
			quoteID := origin.table.quoted
			tenantColumn := "tenant_id"
			if binding.Mode == "junction" {
				fromColumn, toColumn = binding.SourceColumn, binding.TargetColumn
				tableName = edge.plan.junction.qualified()
				tenantColumn = edge.plan.junction.tenantColumn
			}
			if edge.join.Direction == "in" {
				fromColumn, toColumn = toColumn, fromColumn
			}
			fromEdge := quoteID(edgeAlias) + "." + quoteID(fromColumn)
			toEdge := quoteID(edgeAlias) + "." + quoteID(toColumn)
			if binding.Mode == "junction" {
				originKeyColumn, _ := origin.table.column(origin.table.keyColumn)
				targetKeyColumn, _ := target.table.column(target.table.keyColumn)
				fromEdge = linkExactColumn(origin.table, fromEdge, originKeyColumn)
				toEdge = linkExactColumn(target.table, toEdge, targetKeyColumn)
			}
			var edgeTenant string
			temporal, temporalArgs := temporalLinkPredicate(edge.current.Definition.Link, edgeAlias, asOf)
			if tenantColumn != "" {
				column := quoteID(edgeAlias) + "." + quoteID(tenantColumn)
				mark := "?"
				if binding.Mode == "junction" {
					column = linkExactColumn(origin.table, column, c.SourceColumn{DataType: "string"})
					mark = sourceExactStringParameter(origin.table)
				}
				edgeTenant = column + "=" + mark
			}
			if edge.join.Type == "left" {
				predicate := right[target.node.ID]
				// Join only visible edges and targets before null-extending the root.
				from += " LEFT JOIN (" + tableName + " AS " + quoteID(edgeAlias) +
					" JOIN " + rowTableSQL(target) + " AS " + quoteID(target.node.ID) +
					" ON " + toEdge + "=" + targetKey + " AND " + strings.Join(predicate.conditions, " AND ") +
					") ON " + fromEdge + "=" + originKey
				if edgeTenant != "" {
					from += " AND " + edgeTenant
					predicate.args = append(predicate.args, p.TenantID)
				}
				if temporal != "" {
					from += " AND (" + temporal + ")"
					predicate.args = append(predicate.args, temporalArgs...)
				}
				joinArgs = append(joinArgs, predicate.args...)
				continue
			}
			edgeIndex, targetIndex := "", ""
			if plan.driver == "mysql" && binding.Mode == "managed" && (len(plan.edges) > 1 || aggregate) {
				// Follow the bound endpoint through the tenant-prefixed indexes.
				// A covering edge scan can otherwise be chosen for every root.
				index := "edge_pair"
				if edge.join.Direction == "in" {
					index = "edge_reverse"
				}
				edgeIndex = " FORCE INDEX FOR JOIN (" + quoteID(index) + ")"
				targetIndex = " FORCE INDEX FOR JOIN (PRIMARY)"
			}
			from += " JOIN " + tableName + " AS " + quoteID(edgeAlias) + edgeIndex + " ON " + fromEdge + "=" + originKey
			if temporal != "" {
				from += " AND (" + temporal + ")"
				joinArgs = append(joinArgs, temporalArgs...)
			}
			from += " JOIN " + rowTableSQL(target) + " AS " + quoteID(target.node.ID) + targetIndex + " ON " + toEdge + "=" + targetKey
			if edgeTenant != "" {
				conditions = append(conditions, edgeTenant)
				args = append(args, p.TenantID)
			}
		} else {
			holder, referenced := origin, target
			originHolds := (binding.ForeignKeySide == "source" && edge.join.Direction == "out") || (binding.ForeignKeySide == "target" && edge.join.Direction == "in")
			if !originHolds {
				holder, referenced = target, origin
			}
			key, _ := referenced.table.column(referenced.table.keyColumn)
			foreign := linkExactColumn(holder.table, rowColumn(holder, binding.ForeignKeyColumn), key)
			reference, _ := plan.rowKey(referenced)
			join, on := " JOIN ", foreign+"="+reference
			if edge.join.Type == "left" {
				predicate := right[target.node.ID]
				join = " LEFT JOIN "
				on += " AND " + strings.Join(predicate.conditions, " AND ")
				joinArgs = append(joinArgs, predicate.args...)
			}
			from += join + rowTableSQL(target) + " AS " + target.table.quoted(target.node.ID) + " ON " + on
		}
	}
	args = append(joinArgs, args...)
	return from, conditions, args, nil
}

func compileRowQuery(plan *rowQueryPlan, p c.Principal, q c.QuerySpec, secret string) (rowCompiledQuery, error) {
	compiled, err := compileRowStatement(plan, p, q, secret)
	if err == nil {
		compiled.SQL = plan.bind(compiled.SQL)
	}
	return compiled, err
}

// Keep placeholders unnumbered until the entire statement is assembled.
// Cross-source queries prepend a JSON_TABLE input before every other argument.
func compileRowStatement(plan *rowQueryPlan, p c.Principal, q c.QuerySpec, secret string) (rowCompiledQuery, error) {
	compiled := rowCompiledQuery{Limit: q.Page.Limit}
	if err := normalizeQueryAsOf(&q); err != nil {
		return compiled, err
	}
	if plan.federated {
		compiled.needed = map[string]bool{}
	}
	allProperties, allowed := []c.Property{}, []string{}
	properties := map[string]c.Property{}
	owners := map[string]rowQueryNode{}
	for _, node := range plan.nodes {
		for _, property := range node.current.Definition.Schema.Properties {
			id := node.node.ID + "." + property.ID
			copy := property
			copy.ID = id
			copy.Name = node.node.Alias + "." + property.Name
			if leftRowTarget(plan, node.node.ID) {
				copy.Required, copy.Nullable = false, true
			}
			allProperties = append(allProperties, copy)
			properties[id] = copy
			owners[id] = node
			if fieldAllowed(node.decision.ReadFields, property.ID) {
				allowed = append(allowed, id)
			}
		}
	}
	if q.Aggregate == nil {
		for _, field := range rowEdgeProperties(plan) {
			allProperties = append(allProperties, field)
			properties[field.ID] = field
			allowed = append(allowed, field.ID)
		}
	}
	var edgeKeys postgresRowEdgeKeys
	columnFor := func(property c.Property, comparison bool) (string, error) {
		if strings.HasPrefix(property.ID, "en") {
			if plan.platformPostgres() {
				return edgeKeys.column(property, comparison)
			}
			return rowEdgeColumn(property, comparison)
		}
		node, ok := owners[property.ID]
		if !ok {
			return "", problem(422, "unknown_field", "关联字段引用未知对象")
		}
		original := property
		if plan.federated {
			compiled.needed[property.ID] = true
		}
		original.ID = strings.TrimPrefix(property.ID, node.node.ID+".")
		return plan.rowFieldColumn(node, original, comparison)
	}
	columns := []string{}
	for _, node := range plan.nodes {
		columns = append(columns, plan.rowIDColumn(node))
	}
	seen := map[string]bool{}
	for _, id := range q.Select {
		property, ok := properties[id]
		if !ok {
			return compiled, problem(422, "unknown_field", "关联投影字段不存在")
		}
		if seen[id] {
			return compiled, problem(422, "duplicate_field", "关联投影字段重复")
		}
		if !fieldAllowed(allowed, id) {
			return compiled, problem(403, "forbidden_field", "无权读取关联属性")
		}
		column, err := columnFor(property, false)
		if err != nil {
			return compiled, err
		}
		seen[id] = true
		compiled.Fields = append(compiled.Fields, property)
		compiled.ScanFields = append(compiled.ScanFields, property)
		columns = append(columns, column)
	}
	filterSchema := &c.Schema{Properties: allProperties}
	if plan.driver == "sqlite" {
		filterSchema.StorageBinding = plan.nodes[0].current.Definition.Schema.StorageBinding
	}
	compiler := expressionCompiler{schema: filterSchema, allowed: allowed, column: func(property c.Property) (string, error) { return columnFor(property, true) }, parameter: mappedParameter(plan.driver)}
	user, userArgs, err := compiler.compile(q.Where, 0)
	if err != nil {
		return compiled, err
	}
	conditions, args := []string{"(" + user + ")"}, userArgs
	from, conditions, args, err := rowQueryFrom(plan, p, q.Aggregate != nil, q.AsOf, conditions, args)
	if err != nil {
		return compiled, err
	}
	if q.Aggregate != nil {
		fields, err := rowCountFields(q, func(id string) (c.Property, error) {
			property, ok := properties[id]
			if !ok {
				return c.Property{}, problem(422, "unknown_field", "关联汇总字段不存在")
			}
			if !fieldAllowed(allowed, id) {
				return c.Property{}, problem(403, "forbidden_field", "无权使用关联汇总属性")
			}
			return property, nil
		})
		if err != nil {
			return compiled, err
		}
		columns = columns[:0]
		groupColumns := make([]string, 0, len(q.Aggregate.GroupBy))
		groupFields := make([]c.Property, 0, len(q.Aggregate.GroupBy))
		groups := map[string]bool{}
		for _, id := range q.Aggregate.GroupBy {
			property, ok := properties[id]
			if !ok || groups[id] || property.DataType == "text" || property.DataType == "longtext" {
				return compiled, problem(422, "invalid_row_aggregate", "分组字段必须存在、唯一且支持分组")
			}
			if !fieldAllowed(allowed, id) {
				return compiled, problem(403, "forbidden_field", "无权使用关联分组字段")
			}
			column, err := columnFor(property, true)
			if err != nil {
				return compiled, err
			}
			groups[id] = true
			groupColumns = append(groupColumns, column)
			groupFields = append(groupFields, property)
		}
		columns = append(columns, groupColumns...)
		for index, measure := range q.Aggregate.Measures {
			if rowNumericMeasure(measure.Op) {
				column, err := columnFor(properties[measure.Field], false)
				if err != nil {
					return compiled, err
				}
				if plan.driver == "sqlite" && (measure.Op == "sum" || measure.Op == "avg") {
					columns = append(columns, column) // Resolve paired SUM/AVG below.
					continue
				}
				expression := strings.ToUpper(measure.Op) + "(" + column + ")"
				if measure.Op == "avg" {
					scale := fields[index].Scale
					decimal := fmt.Sprintf("DECIMAL(65,%d)", scale)
					inputType := decimal
					if plan.platformPostgres() {
						// As in single-model AVG, retain guard digits for a bigint
						// divisor until rounding to the declared output scale.
						inputType = fmt.Sprintf("NUMERIC(85,%d)", scale+20)
					}
					expression = fmt.Sprintf("CAST(ROUND(AVG(CAST(%s AS %s)),%d) AS %s)", column, inputType, scale, decimal)
				} else if measure.Op == "sum" && plan.platformPostgres() {
					expression = fmt.Sprintf("CAST(%s AS NUMERIC(65,%d))", expression, fields[index].Scale)
				}
				columns = append(columns, expression)
				continue
			}
			expression := "COUNT(*)"
			if measure.Field != "" {
				key, _ := plan.rowKey(*rowNodeByID(plan, measure.Field))
				if measure.Op == "countDistinct" {
					key = "DISTINCT " + key
				}
				expression = "COUNT(" + key + ")"
			}
			columns = append(columns, expression)
		}
		if plan.driver == "sqlite" {
			compileSQLiteSumAvg(q.Aggregate, columns)
		}
		compiled.Fields = append(groupFields, fields...)
		prefix := rowQuerySelect(plan.driver)
		fixedOrder := plan.driver == "mysql" && plan.nodes[0].platformStorage()
		for _, edge := range plan.edges {
			fixedOrder = fixedOrder && edge.join.Type != "left" && edge.current.Definition.Link.StorageBinding.Mode == "managed"
		}
		if fixedOrder {
			prefix = "SELECT /*+ MAX_EXECUTION_TIME(10000) JOIN_FIXED_ORDER() */ "
		}
		statement := prefix + strings.Join(columns, ",") + " FROM " + from + " WHERE " + strings.Join(conditions, " AND ")
		if len(groupColumns) > 0 {
			statement += " GROUP BY " + strings.Join(groupColumns, ",")
			order := make([]string, len(groupColumns))
			for i := range order {
				order[i] = strconv.Itoa(i+1) + " ASC"
				if plan.driver == "postgresql" {
					order[i] += " NULLS FIRST"
				}
			}
			statement += " ORDER BY " + strings.Join(order, ",") + " LIMIT " + strconv.Itoa(c.MaxAggregateGroups+1)
		}
		compiled.SQL = statement
		compiled.Args = args
		token := q.Page.Cursor
		q.Page.Cursor = ""
		compiled.Fingerprint = digest([]any{q, plan.physical})
		compiled.Offset, err = rowCountOffset(p, plan, token, compiled.Fingerprint, secret)
		return compiled, err
	}
	orderParts := []string{}
	descending := false
	if len(q.OrderBy) > 0 {
		order := q.OrderBy[0]
		property, ok := properties[order.Field]
		if !ok {
			return compiled, problem(422, "unknown_field", "关联排序属性不存在")
		}
		if !fieldAllowed(allowed, property.ID) {
			return compiled, problem(403, "forbidden_field", "无权使用关联属性排序")
		}
		if property.DataType == "text" || property.DataType == "longtext" {
			return compiled, problem(422, "unsupported_sort", "关联查询不支持text/longtext排序")
		}
		direction := strings.ToLower(order.Direction)
		if direction != "asc" && direction != "desc" {
			return compiled, problem(422, "invalid_order", "排序方向须为asc或desc")
		}
		descending = direction == "desc"
		column, e := columnFor(property, true)
		if e != nil {
			return compiled, e
		}
		compiled.Sort = &property
		orderText := column + " " + strings.ToUpper(direction)
		if plan.driver == "postgresql" {
			if descending {
				orderText += " NULLS LAST"
			} else {
				orderText += " NULLS FIRST"
			}
		}
		orderParts = append(orderParts, orderText)
		if !seen[property.ID] {
			compiled.ScanFields = append(compiled.ScanFields, property)
			scanColumn, e := columnFor(property, false)
			if e != nil {
				return compiled, e
			}
			columns = append(columns, scanColumn)
		}
	}
	for _, node := range plan.nodes {
		column, _ := plan.rowKey(node)
		order := column + " ASC"
		if plan.driver == "postgresql" && leftRowTarget(plan, node.node.ID) {
			order += " NULLS FIRST"
		}
		orderParts = append(orderParts, order)
	}
	bound := q
	bound.Page.Cursor = ""
	compiled.Fingerprint = digest(struct {
		Query    c.QuerySpec
		Physical string
	}{bound, plan.physical})
	if q.Page.Cursor != "" {
		cursor, e := parseBoundCursor(secret, q.Page.Cursor, false)
		if e != nil {
			return compiled, e
		}
		if cursor.Fingerprint != compiled.Fingerprint || cursor.TenantID != p.TenantID || cursor.Subject != p.Subject || cursor.SchemaID != plan.nodes[0].node.SchemaID || cursor.Digest != plan.definitions || cursor.Authorization != plan.authorization {
			return compiled, problem(422, "invalid_cursor", "关联查询、定义、来源结构或授权已改变，请重新运行")
		}
		var last rowCursorValues
		if json.Unmarshal(cursor.LastValue, &last) != nil {
			return compiled, problem(422, "invalid_cursor", "关联游标内容不合法")
		}
		keyArgs, e := rowKeyArguments(plan, last.Keys)
		if e != nil {
			return compiled, e
		}
		after, afterArgs := rowKeysAfter(plan, keyArgs)
		if compiled.Sort == nil {
			conditions = append(conditions, after)
			args = append(args, afterArgs...)
		} else {
			property := *compiled.Sort
			value, e := typedValue(property, last.Sort)
			if e != nil {
				return compiled, problem(422, "invalid_cursor", "关联游标排序值不合法")
			}
			column, e := columnFor(property, true)
			if e != nil {
				return compiled, e
			}
			if value == nil {
				if descending {
					conditions = append(conditions, "("+column+" IS NULL AND "+after+")")
				} else {
					conditions = append(conditions, "("+column+" IS NOT NULL OR ("+column+" IS NULL AND "+after+"))")
				}
				args = append(args, afterArgs...)
			} else {
				op, nulls := ">", ""
				if descending {
					op = "<"
					if property.Nullable {
						nulls = " OR " + column + " IS NULL"
					}
				}
				mark := mappedParameter(plan.driver)(property)
				conditions = append(conditions, "("+column+op+mark+" OR ("+column+"="+mark+" AND "+after+")"+nulls+")")
				args = append(args, value, value)
				args = append(args, afterArgs...)
			}
		}
	}
	prefix := rowQuerySelect(plan.driver)
	if plan.driver == "mysql" && len(plan.edges) > 1 && plan.nodes[0].platformStorage() {
		// Managed paths follow tenant-prefixed edge indexes from each bound
		// endpoint. Starting with two independent edge scans can expand work
		// before MySQL applies their shared endpoint join.
		prefix = "SELECT /*+ MAX_EXECUTION_TIME(10000) JOIN_FIXED_ORDER() */ "
	}
	if len(edgeKeys) > 0 {
		keys, keyArgs := make([]string, len(edgeKeys)), make([]any, len(edgeKeys))
		for i, id := range edgeKeys {
			keys[i] = "CAST(? AS text) AS k" + strconv.Itoa(i)
			keyArgs[i] = id
		}
		from = "(SELECT " + strings.Join(keys, ",") + ") AS af_keys CROSS JOIN " + from
		args = append(keyArgs, args...)
	}
	compiled.SQL = prefix + strings.Join(columns, ",") + " FROM " + from + " WHERE " + strings.Join(conditions, " AND ") + " ORDER BY " + strings.Join(orderParts, ",") + " LIMIT ?"
	compiled.Args = append(args, compiled.Limit+1)
	compiled.Fields = safeQueryProperties(compiled.Fields)
	return compiled, nil
}

func (h *handler) rowQueryGates(ctx context.Context, tx *sql.Tx, p c.Principal, plan *rowQueryPlan) error {
	if !plan.nodes[0].platformStorage() {
		links := make([]*linkPlan, len(plan.edges))
		for i, edge := range plan.edges {
			links[i] = edge.plan
		}
		if err := h.lockLinkSources(ctx, tx, p.TenantID, false, links...); err != nil {
			return err
		}
	}
	for _, currents := range [][]c.CurrentDefinition{func() []c.CurrentDefinition {
		out := []c.CurrentDefinition{}
		for _, node := range plan.nodes {
			out = append(out, node.current)
		}
		return out
	}(), func() []c.CurrentDefinition {
		out := []c.CurrentDefinition{}
		for _, edge := range plan.edges {
			out = append(out, edge.current)
		}
		return out
	}()} {
		sort.Slice(currents, func(i, j int) bool { return currents[i].Definition.ID < currents[j].Definition.ID })
		previous := ""
		for _, current := range currents {
			if current.Definition.ID == previous {
				continue
			}
			previous = current.Definition.ID
			if err := h.checkGate(ctx, tx, p, current, plan.nodes[0].platformStorage()); err != nil {
				return err
			}
		}
	}
	return nil
}
func (h *handler) recheckRowQuery(ctx context.Context, p c.Principal, plan *rowQueryPlan) error {
	for _, node := range plan.nodes {
		current, err := h.current(ctx, p.TenantID, node.node.SchemaID)
		if err != nil {
			return err
		}
		if current.ETag != node.current.ETag || c.EnumContextDigest(current.Definition) != c.EnumContextDigest(node.current.Definition) {
			return problem(409, "definition_changed", "关联对象定义已改变，请重新查询")
		}
		if err := h.recheck(ctx, p, "definition.read", node.node.SchemaID, node.definitionDecision); err != nil {
			return err
		}
		if err := h.recheck(ctx, p, "instance.query", node.node.SchemaID, node.decision); err != nil {
			return err
		}
	}
	for _, edge := range plan.edges {
		current, err := h.currentLink(ctx, p, edge.current.Definition.ID)
		if err != nil {
			return err
		}
		if current.ETag != edge.current.ETag {
			return problem(409, "definition_changed", "关联定义已改变，请重新查询")
		}
		decision, err := h.authorizeKind(ctx, p, "definition.read", edge.current.Definition.ID, c.KindLink)
		if err != nil {
			return err
		}
		if digest(decision) != digest(edge.definitionDecision) {
			return problem(409, "authorization_changed", "关联定义发现授权已改变")
		}
		if err := h.recheckLink(ctx, p, "link.query", edge.current.Definition.ID, edge.decision); err != nil {
			return err
		}
	}
	for _, node := range plan.nodes {
		if err := h.recheckEnums(ctx, node.current); err != nil {
			return err
		}
	}
	return nil
}

type rowQueryRunner interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readRowQuery(ctx context.Context, runner rowQueryRunner, plan *rowQueryPlan, compiled rowCompiledQuery) (c.QueryResult, rowCursorValues, error) {
	result := c.QueryResult{RowMode: true, Data: []c.Instance{}, Rows: []c.QueryRow{}, Fields: compiled.Fields}
	last := rowCursorValues{}
	budget, err := newQueryBudget(safeQueryProperties(compiled.Fields))
	if err != nil {
		return result, last, err
	}
	rows, err := runner.QueryContext(ctx, compiled.SQL, compiled.Args...)
	if err != nil {
		if plan.platformPostgres() {
			return result, last, err
		}
		return result, last, problem(422, "source_query_failed", "无法执行关联行查询，请核对源结构及数据库读取权限")
	}
	defer rows.Close()
	for rows.Next() {
		if len(result.Rows) == compiled.Limit {
			result.HasMore = true
			break
		}
		values, dest := make([]any, len(plan.nodes)+len(compiled.ScanFields)), make([]any, len(plan.nodes)+len(compiled.ScanFields))
		for i := range values {
			dest[i] = &values[i]
		}
		if err = rows.Scan(dest...); err != nil {
			return result, last, err
		}
		if err = budget.checkDatabaseRow(values); err != nil {
			return result, last, err
		}
		item := c.QueryRow{Values: map[string]json.RawMessage{}, Entities: []c.QueryRowEntity{}}
		keys := []string{}
		for i, node := range plan.nodes {
			var id string
			if values[i] == nil && leftRowTarget(plan, node.node.ID) {
				keys = append(keys, "")
				continue
			}
			if node.platformStorage() {
				id = dbString(values[i])
				if !uuidPattern.MatchString(id) {
					return result, last, problem(409, "source_drift", "平台对象标识无法稳定表示")
				}
			} else {
				id, err = mappedDatabaseID(node.table, values[i])
				if err != nil {
					return result, last, err
				}
			}
			keys = append(keys, id)
			item.Entities = append(item.Entities, c.QueryRowEntity{NodeID: node.node.ID, SchemaID: node.node.SchemaID, InstanceID: id})
		}
		last = rowCursorValues{Keys: keys}
		item.ID = digest(item.Entities)
		for i, property := range compiled.ScanFields {
			value := values[len(plan.nodes)+i]
			if plan.driver == "sqlite" && property.DataType == "text" && value != nil {
				if text, ok := value.(string); !ok || !utf8.ValidString(text) {
					return result, last, problem(409, "source_drift", "SQLite 文本超出属性预算或不是有效的 UTF-8")
				}
			}
			raw, e := mappedRawValue(property, value)
			if e != nil {
				return result, last, e
			}
			if compiled.Sort != nil && compiled.Sort.ID == property.ID {
				last.Sort = raw
			}
			for _, selected := range compiled.Fields {
				if selected.ID == property.ID {
					item.Values[property.ID] = raw
					break
				}
			}
		}
		if err = budget.add(item); err != nil {
			return result, last, err
		}
		result.Rows = append(result.Rows, item)
	}
	if err = rows.Err(); err != nil {
		return result, last, err
	}
	if err = rows.Close(); err != nil {
		return result, last, err
	}
	return result, last, nil
}

func (h *handler) executeRowQuery(ctx context.Context, p c.Principal, q c.QuerySpec) (c.QueryResult, error) {
	plan, err := h.planRowQuery(ctx, p, q)
	if err != nil {
		return c.QueryResult{}, err
	}
	defer plan.close()
	var compiled rowCompiledQuery
	if !plan.federated {
		compiled, err = compileRowQuery(plan, p, q, h.cfg.CursorSecret)
		if err != nil {
			return c.QueryResult{}, err
		}
	}
	var result c.QueryResult
	var last rowCursorValues
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.rowQueryGates(ctx, tx, p, plan); err != nil {
			return err
		}
		var runner rowQueryRunner = tx
		var err error
		if plan.federated {
			compiled, err = compileCrossSourceRows(ctx, plan, p, q, h.cfg.CursorSecret)
			if err != nil {
				return err
			}
		} else if plan.driver == "sqlite" {
			endpoints := make([]*mappedTable, 0, len(plan.edges)*2)
			for _, edge := range plan.edges {
				endpoints = append(endpoints, edge.plan.sourceTables[0], edge.plan.targetTables[0])
			}
			snapshot, e := sqliteQuerySnapshot(ctx, endpoints)
			if e != nil {
				return e
			}
			defer snapshot.Rollback()
			runner = snapshot
		} else if !plan.nodes[0].platformStorage() {
			runner = plan.nodes[0].table.db
		}
		if plan.platformPostgres() {
			// Match the MySQL join deadline without changing pool state.
			if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '10s'"); err != nil {
				return err
			}
		}
		if q.Aggregate != nil {
			result, err = readRowCounts(ctx, runner, compiled)
		} else {
			result, last, err = readRowQuery(ctx, runner, plan, compiled)
		}
		if err != nil {
			if plan.platformPostgres() {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				code := postgresErrorCode(err)
				if code == "57014" {
					return context.DeadlineExceeded
				}
				if q.Aggregate != nil && code == "22003" {
					return problem(422, "aggregate_numeric_range", "关联聚合超出受支持的精度或范围")
				}
				if plan.federated && code == "22P05" {
					// PostgreSQL jsonb cannot represent an embedded NUL from MySQL.
					return problem(409, "source_drift", "跨源关联值无法转换为平台文本")
				}
				if code == "22003" || code == "22P02" {
					return problem(409, "source_drift", "关系属性值超出声明的类型或范围")
				}
			}
			return err
		}
		return h.recheckRowQuery(ctx, p, plan)
	})
	if err != nil {
		return c.QueryResult{}, err
	}
	if q.Aggregate != nil {
		return pageRowCounts(p, plan, compiled, h.cfg.CursorSecret, result)
	}
	if result.HasMore && len(result.Rows) > 0 {
		value, _ := json.Marshal(last)
		result.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{Fingerprint: compiled.Fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: plan.nodes[0].node.SchemaID, Digest: plan.definitions, Authorization: plan.authorization, LastID: result.Rows[len(result.Rows)-1].ID, LastValue: value, Expires: time.Now().Add(time.Hour).Unix()})
	}
	return result, err
}
