package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type subtypeMember struct {
	current  c.CurrentDefinition
	decision c.Decision
}
type subtypePlan struct {
	root                                c.CurrentDefinition
	decision                            c.Decision
	family                              c.SchemaFamily
	members                             []subtypeMember
	query                               c.QuerySpec
	fields, scan                        []c.Property
	sort                                *c.Property
	statement                           string
	args                                []any
	fingerprint, authorization, version string
	offset                              int
}

func subtypeCompatibleField(root, child c.Property) bool {
	root.InheritedFrom, child.InheritedFrom = "", ""
	root.BackfillFromFieldID, child.BackfillFromFieldID = "", ""
	return digest(root) == digest(child)
}

func (h *handler) planSubtypeQuery(ctx context.Context, p c.Principal, q c.QuerySpec) (*subtypePlan, error) {
	if !q.IncludeSubtypes || q.Via != nil || q.Rows != nil || q.Relation != nil {
		return nil, problem(422, "subtype_query_unsupported", "子类型展开仅支持根模型查询，不能混用关系路径")
	}
	root, err := h.resolve(ctx, p, q.From)
	if err != nil {
		return nil, err
	}
	if err = validateSchema(root.Definition); err != nil {
		return nil, err
	}
	if root.Definition.Schema.StorageBinding != nil {
		return nil, problem(422, "subtype_query_unsupported", "子类型展开仅支持平台托管模型")
	}
	decision, err := h.authorize(ctx, p, "instance.query", root.Definition.ID)
	if err != nil {
		return nil, err
	}
	plan := &subtypePlan{root: root, decision: decision, query: q}
	plan.query.From = c.Source{SchemaID: root.Definition.ID}
	plan.family, err = h.schemaFamily(ctx, p.TenantID, root.Definition.ID)
	if err != nil {
		return nil, err
	}
	plan.version = familyVersion(plan.family)
	base := plan.query
	base.Page.Cursor = ""
	var aggregate compiledAggregate
	if q.Aggregate != nil {
		none := decision
		none.RowFilter = nil
		aggregate, err = compileAggregateQuery(root.Definition, root.ETag, p, none, base, h.cfg.CursorSecret)
		if err != nil {
			return nil, err
		}
		plan.query = aggregate.Bound
		plan.query.Page = q.Page
		plan.fields = aggregate.Fields
		required := map[string]bool{}
		for _, id := range plan.query.Aggregate.GroupBy {
			required[id] = true
		}
		for _, m := range plan.query.Aggregate.Measures {
			if m.Field != "" {
				required[m.Field] = true
			}
		}
		var collect func(*c.Expression)
		collect = func(e *c.Expression) {
			if e == nil {
				return
			}
			if e.Field != "" {
				f, _ := findProjectionProperty(root.Definition.Schema, e.Field)
				required[f.ID] = true
			}
			for i := range e.Args {
				collect(&e.Args[i])
			}
		}
		collect(base.Where)
		for _, f := range root.Definition.Schema.Properties {
			if required[f.ID] {
				plan.scan = append(plan.scan, f)
			}
		}
	} else {
		compiled, e := compileQuery(root.Definition, root.ETag, p, decision, base, h.cfg.CursorSecret)
		if e != nil {
			return nil, e
		}
		plan.fields, plan.scan, plan.sort = compiled.Projection, compiled.ScanFields, compiled.Sort
		for _, f := range plan.fields {
			if isRelationCalculation(f) {
				return nil, problem(422, "subtype_query_unsupported", "子类型展开暂不支持关系计算属性")
			}
		}
		for i, key := range plan.query.Select {
			f, _ := findProjectionProperty(root.Definition.Schema, key)
			plan.query.Select[i] = f.ID
		}
		for i, key := range plan.query.OrderBy {
			f, _ := findProjectionProperty(root.Definition.Schema, key.Field)
			plan.query.OrderBy[i].Field = f.ID
			plan.query.OrderBy[i].Direction = strings.ToLower(key.Direction)
		}
	}
	bindExpressionFields(plan.query.Where, root.Definition.Schema)
	for _, current := range plan.family.Definitions {
		var dec c.Decision
		if current.Definition.ID == root.Definition.ID {
			if current.ETag != root.ETag {
				return nil, problem(409, "definition_changed", "根模型已改变")
			}
			dec = decision
		} else {
			dec, err = h.authorize(ctx, p, "instance.query", current.Definition.ID)
			if err != nil {
				var api *apiError
				if errors.As(err, &api) && api.status == 403 {
					continue
				}
				return nil, err
			}
		}
		if current.Definition.Schema.StorageBinding != nil {
			return nil, problem(422, "subtype_query_unsupported", "子类型展开尚不支持外部来源成员")
		}
		if err = validateSchema(current.Definition); err != nil {
			return nil, err
		}
		for _, f := range root.Definition.Schema.Properties {
			other, ok := findProjectionProperty(current.Definition.Schema, f.ID)
			if !ok || !subtypeCompatibleField(f, other) {
				return nil, problem(409, "inheritance_changed", "类型族有效字段不一致")
			}
		}
		if plan.query.Aggregate != nil {
			_, _, _, err = bindAggregateQuery(current.Definition, dec, base)
		} else {
			_, err = compileQuery(current.Definition, current.ETag, p, dec, base, h.cfg.CursorSecret)
		}
		if err != nil {
			return nil, err
		}
		plan.members = append(plan.members, subtypeMember{current, dec})
	}
	auth := []any{}
	for _, m := range plan.members {
		auth = append(auth, []any{m.current.Definition.ID, m.decision})
	}
	plan.authorization = digest(auth)
	fingerprintQuery := plan.query
	fingerprintQuery.Page.Cursor = ""
	plan.fingerprint = digest(fingerprintQuery)
	union, unionArgs, err := plan.subtypeUnion(p)
	if err != nil {
		return nil, err
	}
	if q.Aggregate != nil {
		plan.statement = strings.Replace(aggregate.SQL, "FROM "+quote(tableName(root.Definition.ID)), "FROM ("+union+") AS `af_subtypes`", 1)
		plan.args = append(unionArgs, aggregate.Args...)
		if q.Page.Cursor != "" {
			cur, e := plan.cursor(h.cfg.CursorSecret, p, q.Page.Cursor, false)
			if e != nil {
				return nil, e
			}
			n, e := strconv.Atoi(cur.LastID)
			if e != nil || n < 1 || n > c.MaxAggregateGroups || strconv.Itoa(n) != cur.LastID {
				return nil, problem(422, "invalid_cursor", "子类型聚合游标无效")
			}
			plan.offset = n
		}
		return plan, nil
	}
	conditions := "1=1"
	args := unionArgs
	tie := func(cur pageCursor) string {
		args = append(args, cur.LastSchemaID, cur.LastSchemaID, cur.LastID)
		return "(`af_type`>? OR (`af_type`=? AND `id`>?))"
	}
	order := "`af_type` ASC,`id` ASC"
	if plan.sort != nil {
		order = quote(columnName(plan.sort.ID)) + " " + strings.ToUpper(plan.query.OrderBy[0].Direction) + "," + order
	}
	if q.Page.Cursor != "" {
		cur, e := plan.cursor(h.cfg.CursorSecret, p, q.Page.Cursor, true)
		if e != nil {
			return nil, e
		}
		if plan.sort == nil {
			conditions = tie(cur)
		} else {
			f := *plan.sort
			v, e := typedValue(f, cur.LastValue)
			if e != nil {
				return nil, problem(422, "invalid_cursor", "子类型排序值无效")
			}
			col := quote(columnName(f.ID))
			descending := plan.query.OrderBy[0].Direction == "desc"
			if v == nil {
				if descending {
					conditions = "(" + col + " IS NULL AND " + tie(cur) + ")"
				} else {
					conditions = "(" + col + " IS NOT NULL OR (" + col + " IS NULL AND " + tie(cur) + "))"
				}
			} else {
				op := " > "
				null := ""
				if descending {
					op = " < "
					if f.Nullable {
						null = " OR " + col + " IS NULL"
					}
				}
				args = append(args, v, v)
				conditions = "(" + col + op + parameter(f) + " OR (" + col + "=" + parameter(f) + " AND " + tie(cur) + ")" + null + ")"
			}
		}
	}
	plan.statement = "SELECT `af_type`,`id`,`etag`"
	for _, f := range plan.scan {
		plan.statement += "," + quote(columnName(f.ID))
	}
	plan.statement += " FROM (" + union + ") AS `af_subtypes` WHERE " + conditions + " ORDER BY " + order + " LIMIT ?"
	plan.args = append(args, q.Page.Limit+1)
	return plan, nil
}

func (s *subtypePlan) cursor(secret string, p c.Principal, token string, identity bool) (pageCursor, error) {
	cur, err := parseBoundCursor(secret, token, identity)
	if err != nil {
		return cur, err
	}
	if cur.TenantID != p.TenantID || cur.Subject != p.Subject || cur.SchemaID != s.root.Definition.ID || cur.Digest != s.version || cur.Authorization != s.authorization || cur.Fingerprint != s.fingerprint {
		return cur, problem(422, "invalid_cursor", "子类型集合、定义、权限或查询已改变")
	}
	if identity {
		found := false
		for _, m := range s.members {
			found = found || m.current.Definition.ID == cur.LastSchemaID && !m.current.Definition.Schema.Abstract
		}
		if !found {
			return cur, problem(422, "invalid_cursor", "子类型游标身份无效")
		}
	}
	return cur, nil
}

func (s *subtypePlan) subtypeUnion(p c.Principal) (string, []any, error) {
	branches := []string{}
	args := []any{}
	for _, m := range s.members {
		if m.current.Definition.Schema.Abstract {
			continue
		}
		cols := []string{"? AS `af_type`", "`tenant_id`", "`id`", "`etag`"}
		args = append(args, m.current.Definition.ID)
		for _, f := range s.scan {
			expr := quote(columnName(f.ID))
			if f.Calculation != nil && !storedCalculation(f) {
				var err error
				expr, err = calculationQueryColumn(m.current.Definition.Schema, f)
				if err != nil {
					return "", nil, err
				}
			}
			cols = append(cols, expr+" AS "+quote(columnName(f.ID)))
		}
		user := expressionCompiler{schema: m.current.Definition.Schema, allowed: m.decision.ReadFields, calculated: s.query.Aggregate == nil}
		condition, values, err := user.compile(s.query.Where, 0)
		if err != nil {
			return "", nil, err
		}
		auth := expressionCompiler{schema: m.current.Definition.Schema, allowed: []string{"*"}}
		filter, filterArgs, err := auth.compile(m.decision.RowFilter, 0)
		if err != nil {
			return "", nil, err
		}
		branches = append(branches, "SELECT "+strings.Join(cols, ",")+" FROM "+quote(tableName(m.current.Definition.ID))+" WHERE `tenant_id`=? AND ("+condition+") AND ("+filter+")")
		args = append(args, p.TenantID)
		args = append(args, values...)
		args = append(args, filterArgs...)
	}
	if len(branches) == 0 {
		cols := []string{"NULL AS `af_type`", "NULL AS `tenant_id`", "NULL AS `id`", "NULL AS `etag`"}
		for _, f := range s.scan {
			cols = append(cols, "NULL AS "+quote(columnName(f.ID)))
		}
		branches = append(branches, "SELECT "+strings.Join(cols, ",")+" WHERE 1=0")
	}
	return strings.Join(branches, " UNION ALL "), args, nil
}

func (h *handler) recheckSubtypes(ctx context.Context, p c.Principal, s *subtypePlan) error {
	family, err := h.schemaFamily(ctx, p.TenantID, s.root.Definition.ID)
	if err != nil {
		return err
	}
	if familyVersion(family) != s.version {
		return problem(409, "inheritance_changed", "类型族已改变，请重新查询")
	}
	for _, m := range s.members {
		if err = h.recheck(ctx, p, "instance.query", m.current.Definition.ID, m.decision); err != nil {
			return err
		}
		if err = h.recheckEnums(ctx, m.current); err != nil {
			return err
		}
	}
	return nil
}

func (h *handler) querySubtypes(ctx context.Context, p c.Principal, q c.QuerySpec) (c.QueryResult, error) {
	s, err := h.planSubtypeQuery(ctx, p, q)
	if err != nil {
		return c.QueryResult{}, err
	}
	out := c.QueryResult{Fields: safeQueryProperties(s.fields), Data: []c.Instance{}}
	if q.Aggregate != nil {
		return h.querySubtypeAggregate(ctx, p, s)
	}
	budget, err := newQueryBudget(out.Fields)
	if err != nil {
		return out, err
	}
	var lastValue json.RawMessage
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		for _, m := range s.members {
			if err := h.gate(ctx, tx, p, m.current); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, s.statement, s.args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			values := make([]any, len(s.scan)+3)
			dest := make([]any, len(values))
			for i := range values {
				dest[i] = &values[i]
			}
			if err = rows.Scan(dest...); err != nil {
				rows.Close()
				return err
			}
			if len(out.Data) == q.Page.Limit {
				out.HasMore = true
				break
			}
			if err = budget.checkDatabaseRow(values); err != nil {
				rows.Close()
				return err
			}
			item := c.Instance{SchemaID: dbString(values[0]), ID: dbString(values[1]), ETag: dbString(values[2]), Values: map[string]json.RawMessage{}}
			scanned := map[string]json.RawMessage{}
			for i, f := range s.scan {
				raw, e := rawDatabaseValue(f, values[i+3])
				if e != nil {
					rows.Close()
					return e
				}
				scanned[f.ID] = raw
				if s.sort != nil && f.ID == s.sort.ID {
					lastValue = raw
				}
			}
			for _, f := range s.fields {
				if f.Calculation == nil || storedCalculation(f) {
					item.Values[f.ID] = scanned[f.ID]
				} else {
					raw, e := calculateProperty(f, scanned)
					if e != nil {
						rows.Close()
						return e
					}
					item.Values[f.ID] = raw
				}
			}
			if err = budget.add(item); err != nil {
				rows.Close()
				return err
			}
			out.Data = append(out.Data, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		return h.recheckSubtypes(ctx, p, s)
	})
	if err != nil {
		return c.QueryResult{}, err
	}
	if out.HasMore {
		last := out.Data[len(out.Data)-1]
		out.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{Fingerprint: s.fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: s.root.Definition.ID, Digest: s.version, Authorization: s.authorization, LastID: last.ID, LastSchemaID: last.SchemaID, LastValue: lastValue, Expires: time.Now().Add(15 * time.Minute).Unix()})
	}
	return out, err
}

func (h *handler) querySubtypeAggregate(ctx context.Context, p c.Principal, s *subtypePlan) (c.QueryResult, error) {
	out := c.QueryResult{Data: []c.Instance{}, Fields: safeQueryProperties(s.fields), AggregateMode: true, AggregateRows: []c.AggregateRow{}}
	budget, err := newQueryBudget(out.Fields)
	if err != nil {
		return out, err
	}
	all := []c.AggregateRow{}
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		for _, m := range s.members {
			if e := h.gate(ctx, tx, p, m.current); e != nil {
				return e
			}
		}
		rows, e := tx.QueryContext(ctx, s.statement, s.args...)
		if e != nil {
			return e
		}
		for rows.Next() {
			if len(all) >= c.MaxAggregateGroups {
				rows.Close()
				return problem(422, "aggregate_group_budget", "子类型聚合超过组数预算")
			}
			values := make([]any, len(s.fields))
			dest := make([]any, len(values))
			for i := range values {
				dest[i] = &values[i]
			}
			if e = rows.Scan(dest...); e != nil {
				rows.Close()
				return e
			}
			if e = budget.checkDatabaseRow(values); e != nil {
				rows.Close()
				return e
			}
			item := c.AggregateRow{Values: map[string]json.RawMessage{}}
			for i, f := range s.fields {
				raw, e := rawDatabaseValue(f, values[i])
				if e != nil {
					rows.Close()
					return e
				}
				item.Values[f.ID] = raw
			}
			if e = budget.add(item); e != nil {
				rows.Close()
				return e
			}
			all = append(all, item)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		var warnings int
		if e = tx.QueryRowContext(ctx, "SHOW COUNT(*) WARNINGS").Scan(&warnings); e != nil {
			return e
		}
		if warnings != 0 {
			return problem(422, "aggregate_numeric_range", "子类型汇总产生数值溢出或截断")
		}
		return h.recheckSubtypes(ctx, p, s)
	})
	if err != nil {
		var numeric *mysql.MySQLError
		if errors.As(err, &numeric) && (numeric.Number == 1264 || numeric.Number == 1265 || numeric.Number == 1690) {
			return c.QueryResult{}, problem(422, "aggregate_numeric_range", "子类型聚合超出受支持的精度或范围")
		}
		return c.QueryResult{}, err
	}
	start := s.offset
	if start > len(all) {
		start = len(all)
	}
	end := start + s.query.Page.Limit
	if end > len(all) {
		end = len(all)
	}
	out.AggregateRows = append(out.AggregateRows, all[start:end]...)
	out.HasMore = end < len(all)
	if out.HasMore {
		out.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{Fingerprint: s.fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: s.root.Definition.ID, Digest: s.version, Authorization: s.authorization, LastID: strconv.Itoa(end), Expires: time.Now().Add(15 * time.Minute).Unix()})
	}
	return out, err
}
