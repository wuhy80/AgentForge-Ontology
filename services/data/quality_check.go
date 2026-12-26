package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) registerDataQuality(mux *http.ServeMux) {
	mux.HandleFunc("GET /data/schemas/{schemaId}/quality", h.dataQualityCatalog)
	mux.HandleFunc("POST /data/schemas/{schemaId}/quality/check", h.dataQualityCheck)
}

func qualityRuleFields(rule c.DataQualityRule) []string {
	if rule.Kind == "duplicate" {
		return append([]string{}, rule.FieldIDs...)
	}
	var ids []string
	seen := map[string]bool{}
	var walk func(*c.Expression)
	walk = func(expr *c.Expression) {
		if expr == nil {
			return
		}
		if expr.Field != "" && !seen[expr.Field] {
			seen[expr.Field] = true
			ids = append(ids, expr.Field)
		}
		for i := range expr.Args {
			walk(&expr.Args[i])
		}
	}
	walk(rule.Condition)
	return ids
}

func qualityRulesFor(schema *c.Schema, decision c.Decision, requested []string) ([]c.DataQualityRule, []c.Property, error) {
	if len(requested) > c.MaxDataQualityRules {
		return nil, nil, problem(422, "invalid_quality_rules", "一次最多选择20条质量规则")
	}
	explicit := len(requested) > 0
	requestedIDs := map[string]bool{}
	for _, id := range requested {
		if id == "" || requestedIDs[id] {
			return nil, nil, problem(422, "invalid_quality_rules", "检查规则不可为空或重复")
		}
		requestedIDs[id] = true
	}
	used := map[string]bool{}
	rules := []c.DataQualityRule{}
	for _, rule := range schema.QualityRules {
		ids := qualityRuleFields(rule)
		visible := len(ids) > 0
		for _, id := range ids {
			field, exists := findProperty(schema, id)
			if !exists || field.Deprecated || field.Calculation != nil || !fieldAllowed(decision.ReadFields, id) {
				visible = false
			}
		}
		if !visible || explicit && !requestedIDs[rule.ID] {
			continue
		}
		rules = append(rules, rule)
		delete(requestedIDs, rule.ID)
		for _, id := range ids {
			used[id] = true
		}
	}
	if len(requestedIDs) != 0 {
		return nil, nil, problem(422, "quality_rule_unavailable", "所选检查规则不存在或当前不可用")
	}
	fields := []c.Property{}
	for _, field := range schema.Properties {
		if used[field.ID] {
			fields = append(fields, field)
		}
	}
	return rules, fields, nil
}

func (h *handler) qualityContext(r *http.Request) (c.Principal, c.CurrentDefinition, c.Decision, error) {
	p, err := h.principal(r)
	if err != nil {
		return p, c.CurrentDefinition{}, c.Decision{}, err
	}
	current, err := h.current(r.Context(), p.TenantID, r.PathValue("schemaId"))
	if err != nil {
		return p, current, c.Decision{}, err
	}
	if err = validateSchema(current.Definition); err != nil {
		return p, current, c.Decision{}, err
	}
	if err = c.ValidateQualityRules(current.Definition.Schema, true); err != nil {
		return p, current, c.Decision{}, problem(422, "invalid_quality_rule", "当前质量规则的字段或枚举值不可用")
	}
	decision, err := h.authorize(r.Context(), p, "instance.query", current.Definition.ID)
	if err == nil {
		err = validateOntologySQLDecision(current.Definition, decision)
	}
	return p, current, decision, err
}

func (h *handler) recheckQuality(ctx context.Context, p c.Principal, current c.CurrentDefinition, decision c.Decision) error {
	if err := h.recheck(ctx, p, "instance.query", current.Definition.ID, decision); err != nil {
		return err
	}
	latest, err := h.current(ctx, p.TenantID, current.Definition.ID)
	if err != nil {
		return err
	}
	if latest.ETag != current.ETag || c.EnumContextDigest(latest.Definition) != c.EnumContextDigest(current.Definition) {
		return problem(409, "definition_changed", "模型或规则已改变，请重新检查")
	}
	return h.recheckEnums(ctx, current)
}

func (h *handler) dataQualityCatalog(w http.ResponseWriter, r *http.Request) {
	p, current, decision, err := h.qualityContext(r)
	if err != nil {
		writeError(w, err)
		return
	}
	rules, fields, err := qualityRulesFor(current.Definition.Schema, decision, nil)
	if err == nil {
		err = h.recheckQuality(r.Context(), p, current, decision)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, c.DataQualityCatalog{SchemaID: current.Definition.ID, Rules: rules, Fields: safeQueryProperties(fields)})
}

type qualitySource struct {
	table   *mappedTable
	name    string
	driver  string
	current c.CurrentDefinition
}

func (s qualitySource) rawColumn(alias string, field c.Property) string {
	if s.table == nil {
		return alias + "." + quote(columnName(field.ID))
	}
	return alias + "." + s.table.quoted(field.Mapping.Column)
}

func (s qualitySource) column(alias string) func(c.Property) (string, error) {
	return func(field c.Property) (string, error) {
		col := s.rawColumn(alias, field)
		if field.DataType == "string" || field.DataType == "text" || field.DataType == "longtext" || field.DataType == "uuid" {
			if s.driver == "postgresql" {
				return "CAST(" + col + " AS text) COLLATE \"C\"", nil
			}
			return "BINARY " + col, nil
		}
		return col, nil
	}
}

func (s qualitySource) key(alias string) string {
	if s.table == nil {
		return alias + ".`id`"
	}
	return alias + "." + s.table.quoted(s.table.keyColumn)
}

func (s qualitySource) keyComparison(alias string) (string, string) {
	if s.table == nil {
		return s.key(alias), "?"
	}
	column, _ := s.table.column(s.table.keyColumn)
	if sourceKeyType(column) == "string" {
		if s.driver == "postgresql" {
			return "convert_to(CAST(" + s.key(alias) + " AS text),'UTF8')", "convert_to(CAST(? AS text),'UTF8')"
		}
		return "BINARY " + s.key(alias), "BINARY ?"
	}
	if s.driver == "postgresql" {
		return "CAST(" + s.key(alias) + " AS bigint)", "CAST(? AS bigint)"
	}
	return s.key(alias), "?"
}

func (s qualitySource) tenant(alias string, p c.Principal) (string, []any) {
	if s.table == nil {
		return alias + ".`tenant_id`=?", []any{p.TenantID}
	}
	if s.table.tenantColumn == "" {
		return "1=1", nil
	}
	column := alias + "." + s.table.quoted(s.table.tenantColumn)
	if s.driver == "postgresql" {
		return "convert_to(CAST(" + column + " AS text),'UTF8')=convert_to(CAST(? AS text),'UTF8')", []any{p.TenantID}
	}
	return "BINARY " + column + "=BINARY ?", []any{p.TenantID}
}

func (s qualitySource) fingerprint() string {
	if s.table == nil {
		if s.driver == "postgresql" {
			return "platform:postgresql"
		}
		return "platform"
	}
	t := s.table
	return digest([]string{t.locator(), t.source.ETag, t.catalog.Signature, sourceVersionSignature(t.source)})
}

func compileQualityQuery(source qualitySource, p c.Principal, decision c.Decision, rules []c.DataQualityRule, fields []c.Property, request c.DataQualityCheckRequest, secret string) (string, []any, string, error) {
	schema := source.current.Definition.Schema
	compiler := func(alias string, allowed []string) *expressionCompiler {
		return &expressionCompiler{schema: schema, allowed: allowed, column: source.column(alias), parameter: mappedParameter(source.driver)}
	}
	columns := []string{source.key("a")}
	if source.table == nil {
		columns = append(columns, "a.`etag`")
	}
	for _, field := range fields {
		columns = append(columns, source.rawColumn("a", field))
	}
	args := []any{}
	for _, rule := range rules {
		if rule.Kind == "assertion" {
			condition, values, err := compiler("a", decision.ReadFields).compile(rule.Condition, 0)
			if err != nil {
				return "", nil, "", err
			}
			columns = append(columns, "CASE WHEN COALESCE(("+condition+"),FALSE) THEN 0 ELSE 1 END")
			args = append(args, values...)
			continue
		}
		tenant, values := source.tenant("b", p)
		auth, authArgs, err := compiler("b", []string{"*"}).compile(decision.RowFilter, 0)
		if err != nil {
			return "", nil, "", err
		}
		outerID, _ := source.keyComparison("a")
		innerID, _ := source.keyComparison("b")
		conditions := []string{tenant, "(" + auth + ")", innerID + "<>" + outerID}
		for _, id := range rule.FieldIDs {
			field, _ := findProperty(schema, id)
			outer, _ := source.column("a")(field)
			inner, _ := source.column("b")(field)
			conditions = append(conditions, "("+outer+") IS NOT NULL", "("+inner+")=("+outer+")")
		}
		columns = append(columns, "CASE WHEN EXISTS(SELECT 1 FROM "+source.name+" AS b WHERE "+strings.Join(conditions, " AND ")+") THEN 1 ELSE 0 END")
		args = append(args, values...)
		args = append(args, authArgs...)
	}
	tenant, whereArgs := source.tenant("a", p)
	auth, authArgs, err := compiler("a", []string{"*"}).compile(decision.RowFilter, 0)
	if err != nil {
		return "", nil, "", err
	}
	conditions := []string{tenant, "(" + auth + ")"}
	whereArgs = append(whereArgs, authArgs...)
	fingerprint := digest([]any{"data-quality", rules, source.fingerprint(), request.Limit, c.EnumContextDigest(source.current.Definition)})
	idColumn, idParameter := source.keyComparison("a")
	if request.Cursor != "" {
		cursor, err := parseBoundCursor(secret, request.Cursor, false)
		if err != nil {
			return "", nil, "", err
		}
		if cursor.TenantID != p.TenantID || cursor.Subject != p.Subject || cursor.SchemaID != source.current.Definition.ID || cursor.Digest != bareETag(source.current.ETag) || cursor.Authorization != digest(decision) || cursor.Fingerprint != fingerprint {
			return "", nil, "", problem(422, "invalid_cursor", "模型、规则、来源或权限已改变，请重新检查")
		}
		var id any = cursor.LastID
		if source.table != nil {
			id, err = mappedKeyArgument(source.table, cursor.LastID)
		} else if !uuidPattern.MatchString(cursor.LastID) {
			err = problem(422, "invalid_cursor", "检查游标无效")
		}
		if err != nil {
			return "", nil, "", err
		}
		conditions = append(conditions, idColumn+">"+idParameter)
		whereArgs = append(whereArgs, id)
	}
	args = append(args, whereArgs...)
	args = append(args, request.Limit+1)
	query := "SELECT " + strings.Join(columns, ",") + " FROM " + source.name + " AS a WHERE " + strings.Join(conditions, " AND ") + " ORDER BY " + idColumn + " ASC LIMIT ?"
	// Only generated platform identifiers use backticks. The source
	// compiler has already quoted any external catalog names.
	if source.table == nil {
		return managedSQL(query, source.driver == "postgresql"), args, fingerprint, nil
	}
	return sourceBind(source.driver, query), args, fingerprint, nil
}

func readQualityRows(rows *sql.Rows, source qualitySource, rules []c.DataQualityRule, fields []c.Property, limit int) (c.DataQualityCheckResult, string, error) {
	result := c.DataQualityCheckResult{SchemaID: source.current.Definition.ID, Rules: rules, Fields: safeQueryProperties(fields), Data: []c.DataQualityIssue{}}
	budget, err := newQueryBudget([]any{result.Rules, result.Fields})
	if err != nil {
		return result, "", err
	}
	lastID := ""
	for rows.Next() {
		if result.Checked == limit {
			result.HasMore = true
			break
		}
		base := 1
		if source.table == nil {
			base++
		}
		values := make([]any, base+len(fields))
		flags := make([]bool, len(rules))
		dest := make([]any, len(values)+len(flags))
		for i := range values {
			dest[i] = &values[i]
		}
		for i := range flags {
			dest[len(values)+i] = &flags[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return result, "", err
		}
		if err := budget.checkDatabaseRow(values); err != nil {
			return result, "", err
		}
		instance := c.Instance{SchemaID: source.current.Definition.ID, Values: map[string]json.RawMessage{}}
		if source.table == nil {
			instance.ID, instance.ETag = dbString(values[0]), dbString(values[1])
		} else {
			instance.ID, err = mappedDatabaseID(source.table, values[0])
			if err != nil {
				return result, "", err
			}
		}
		for i, field := range fields {
			raw, err := rawDatabaseValue(field, values[base+i])
			if source.table != nil {
				raw, err = mappedRawValue(field, values[base+i])
			}
			if err != nil {
				return result, "", err
			}
			instance.Values[field.ID] = raw
		}
		issue := c.DataQualityIssue{Instance: instance, RuleIDs: []string{}}
		for i, flag := range flags {
			if flag {
				issue.RuleIDs = append(issue.RuleIDs, rules[i].ID)
			}
		}
		// The input budget also counts valid scanned records. Empty result
		// pages cannot turn an arbitrarily large read into a tiny response.
		if err := budget.add(issue); err != nil {
			return result, "", err
		}
		if len(issue.RuleIDs) > 0 {
			result.Data = append(result.Data, issue)
		}
		result.Checked++
		lastID = instance.ID
	}
	return result, lastID, rows.Err()
}

func (h *handler) dataQualityCheck(w http.ResponseWriter, r *http.Request) {
	p, current, decision, err := h.qualityContext(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var request c.DataQualityCheckRequest
	if err = decode(w, r, &request); err != nil {
		writeError(w, err)
		return
	}
	if request.Limit == 0 {
		request.Limit = c.DefaultDataQualityPage
	}
	if request.Limit < 1 || request.Limit > c.MaxDataQualityPage {
		writeError(w, problem(422, "quality_page", "每批检查记录数须为1至100"))
		return
	}
	rules, fields, err := qualityRulesFor(current.Definition.Schema, decision, request.RuleIDs)
	if err != nil {
		writeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), dataRequestTimeout)
	defer cancel()
	result := c.DataQualityCheckResult{SchemaID: current.Definition.ID, Rules: rules, Fields: safeQueryProperties(fields), Data: []c.DataQualityIssue{}}
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if err := h.gate(ctx, tx, p, current); err != nil {
			return err
		}
		if len(rules) == 0 {
			if request.Cursor != "" {
				return problem(422, "invalid_cursor", "当前没有可用规则，请重新检查")
			}
			return h.recheckQuality(ctx, p, current, decision)
		}
		source := qualitySource{name: quote(tableName(current.Definition.ID)), driver: h.cfg.Engine.Capabilities().Driver, current: current}
		var tables []*mappedTable
		if current.Definition.Schema.StorageBinding != nil {
			var err error
			tables, err = h.mappedTables(ctx, current.Definition, false)
			if err != nil {
				return err
			}
			defer closeMappedTables(tables)
			if len(tables) != 1 {
				return problem(422, "quality_source_unsupported", "质量检查当前要求单个主表来源")
			}
			if err := validateCurrentMappedCatalog(ctx, current, tables); err != nil {
				return err
			}
			source.table, source.name, source.driver = tables[0], tables[0].qualified(), tables[0].source.Driver
		}
		statement, args, fingerprint, err := compileQualityQuery(source, p, decision, rules, fields, request, h.cfg.CursorSecret)
		if err != nil {
			return err
		}
		var rows *sql.Rows
		if source.table == nil {
			rows, err = tx.QueryContext(ctx, statement, args...)
		} else {
			rows, err = source.table.db.QueryContext(ctx, statement, args...)
		}
		if err != nil {
			return err
		}
		var lastID string
		result, lastID, err = readQualityRows(rows, source, rules, fields, request.Limit)
		closeErr := rows.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if result.HasMore {
			result.NextCursor, err = signCursor(h.cfg.CursorSecret, pageCursor{Fingerprint: fingerprint, TenantID: p.TenantID, Subject: p.Subject, SchemaID: current.Definition.ID, Digest: bareETag(current.ETag), Authorization: digest(decision), LastID: lastID, Expires: time.Now().Add(time.Hour).Unix()})
			if err != nil {
				return err
			}
		}
		if _, err := encodeBudgetedJSON(result); err != nil {
			return err
		}
		if source.table != nil {
			latest, _, err := h.loadSource(ctx, p.TenantID, source.table.source.ID)
			if err != nil {
				return err
			}
			if !latest.Enabled || latest.ETag != source.table.source.ETag {
				return problem(409, "source_changed", "数据源配置已改变，请重新检查")
			}
		}
		return h.recheckQuality(ctx, p, current, decision)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, result)
}

// Evaluate explicitly enabled assertion rules against the complete candidate,
// before any side effect. The condition compiler and bound-value SQL preserve
// the same exact scalar and NULL semantics as ordinary queries.
func enforceDataQuality(ctx context.Context, store mutationStore, schema *c.Schema, values map[string]json.RawMessage, decisions []c.Decision) error {
	conditions := []c.Expression{}
	for _, rule := range schema.QualityRules {
		if rule.Kind != "assertion" || !rule.Enforce {
			continue
		}
		for _, id := range qualityRuleFields(rule) {
			for _, decision := range decisions {
				if !fieldAllowed(decision.ReadFields, id) {
					return problem(403, "quality_field_forbidden", "当前写入权限无法核对模型要求的质量规则")
				}
			}
		}
		if rule.Condition == nil {
			return problem(422, "invalid_quality_rule", "模型质量规则不合法")
		}
		conditions = append(conditions, *rule.Condition)
	}
	if len(conditions) == 0 {
		return nil
	}
	err := checkMutationRow(ctx, store, schema, values, &c.Expression{Op: "and", Args: conditions})
	if failure, ok := err.(*apiError); ok && failure.code == "forbidden_row" {
		return problem(422, "quality_violation", "数据不满足模型的强制质量规则，请检查字段值")
	}
	return err
}
