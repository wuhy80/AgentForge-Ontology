package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func mappedTableOwner(ctx context.Context, table *mappedTable) (string, error) {
	var owner sql.NullString
	var err error
	if table.source.Driver == "mysql" {
		err = table.db.QueryRowContext(ctx, "SELECT table_comment FROM information_schema.tables WHERE table_schema=? AND table_name=?", table.namespace, table.name).Scan(&owner)
	} else {
		err = table.db.QueryRowContext(ctx, "SELECT obj_description(c.oid,'pg_class') FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')", table.namespace, table.name).Scan(&owner)
	}
	return owner.String, err
}

func mappedKeyProperty(primary *mappedTable) c.Property {
	for _, property := range primary.properties {
		if property.Mapping.Column == primary.keyColumn {
			property.Nullable = false
			return property
		}
	}
	if primary.managed {
		return c.Property{DataType: "uuid"}
	}
	if column, ok := primary.column(primary.keyColumn); ok {
		return c.Property{DataType: column.DataType, Precision: column.Precision, Scale: column.Scale}
	}
	return c.Property{DataType: "uuid"}
}

func mappedIndexTable(tables []*mappedTable, index c.Index) (*mappedTable, []string, error) {
	var target *mappedTable
	columns := []string{}
	for _, id := range index.FieldIDs {
		table, property, ok := mappedPropertyTable(tables, id)
		if !ok || target != nil && target != table {
			return nil, nil, problem(422, "cross_source_index", "索引的全部属性必须映射到同一来源表")
		}
		target = table
		columns = append(columns, property.Mapping.Column)
	}
	if target == nil {
		return nil, nil, problem(422, "invalid_index", "索引没有可用映射属性")
	}
	if target.tenantColumn != "" && index.Type != "fulltext" {
		columns = append([]string{target.tenantColumn}, columns...)
	}
	return target, columns, nil
}

func mappedColumnDDL(table *mappedTable, property c.Property, column string) (string, error) {
	typeName, err := mappedType(table.source.Driver, property)
	if err != nil {
		return "", err
	}
	nullable := " NOT NULL"
	if property.Nullable {
		nullable = " NULL"
	}
	return table.quoted(column) + " " + typeName + nullable, nil
}

func mappedManagedColumnMatches(table *mappedTable, property c.Property, actual c.SourceColumn) bool {
	normalize := func(value string) string {
		value = strings.ToLower(value)
		value = strings.ReplaceAll(value, "character varying", "varchar")
		return strings.ReplaceAll(value, "numeric(", "decimal(")
	}
	expected, err := mappedType(table.source.Driver, property)
	if err != nil {
		return false
	}
	if property.DataType == "uuid" && table.source.Driver == "mysql" {
		expected = "char(36)"
	}
	if property.DataType == "boolean" && table.source.Driver == "mysql" && normalize(actual.DatabaseType) == "tinyint" {
		actual.DataType = "boolean"
		actual.DatabaseType = "tinyint(1)"
	}
	return mappedColumnCompatible(property, actual, table.source.Driver) && property.Nullable == actual.Nullable && normalize(expected) == normalize(actual.DatabaseType)
}

// A plan contains only SQL compiled from validated mappings. No SQL supplied by
// the caller is accepted. Reverse discovery always returns an empty DDL plan.
func mappedTablePlan(ctx context.Context, d c.Definition, tables []*mappedTable, table *mappedTable) ([]string, error) {
	if d.Schema.Mode == "db_2_schema" {
		return []string{}, nil
	}
	if table.exists {
		owner, err := mappedTableOwner(ctx, table)
		if err != nil {
			return nil, err
		}
		if owner != mappedOwner(d) {
			return nil, problem(422, "unmanaged_table", "目标存在未纳管表，正向建模不能接管或覆盖；已有表请使用数据库反向建模")
		}
	}
	keyProperty := mappedKeyProperty(tables[0])
	keyProperty.Nullable = false
	if sourceKeyType(c.SourceColumn{DataType: keyProperty.DataType}) == "" {
		return nil, problem(422, "invalid_source_key", "主表稳定主键只支持整数、短文本或UUID")
	}
	columns := []string{}
	expected := map[string]bool{table.keyColumn: true}
	if table.tenantColumn != "" {
		expected[table.tenantColumn] = true
		columns = append(columns, table.quoted(table.tenantColumn)+" varchar(128) NOT NULL")
	}
	keyDDL, err := mappedColumnDDL(table, keyProperty, table.keyColumn)
	if err != nil {
		return nil, err
	}
	columns = append(columns, keyDDL)
	statements := []string{}
	for _, property := range sortedMappedProperties(table.properties) {
		column := property.Mapping.Column
		if expected[column] {
			if column != table.keyColumn {
				return nil, problem(422, "reserved_column", "属性映射与保留隔离列冲突")
			}
			if sourceKeyType(c.SourceColumn{DataType: property.DataType}) != sourceKeyType(c.SourceColumn{DataType: keyProperty.DataType}) {
				return nil, problem(422, "incompatible_source_key", "来源关联键属性必须与主表稳定主键类型一致")
			}
			continue
		}
		expected[column] = true
		ddl, err := mappedColumnDDL(table, property, column)
		if err != nil {
			return nil, err
		}
		columns = append(columns, ddl)
		if table.exists {
			actual, exists := table.column(column)
			if exists {
				if !mappedManagedColumnMatches(table, property, actual) {
					return nil, problem(422, "source_drift", "已纳管目标列与当前定义不一致，不能自动改类型或约束")
				}
			} else {
				if !property.Nullable {
					return nil, problem(422, "unsafe_migration", "已有目标表仅允许安全追加可空列")
				}
				statements = append(statements, "ALTER TABLE "+table.qualified()+" ADD COLUMN "+ddl)
			}
		}
	}
	keyColumns := []string{table.keyColumn}
	if table.tenantColumn != "" {
		keyColumns = []string{table.tenantColumn, table.keyColumn}
	}
	quotedKeys := []string{}
	for _, column := range keyColumns {
		quotedKeys = append(quotedKeys, table.quoted(column))
	}
	columns = append(columns, "PRIMARY KEY ("+strings.Join(quotedKeys, ",")+")")
	if table.exists {
		for _, actual := range table.catalog.Columns {
			if !expected[actual.Name] {
				return nil, problem(422, "source_drift", "目标表出现未登记列；请核对漂移，平台不会静默删除列")
			}
		}
		key, exists := table.column(table.keyColumn)
		if !exists || key.Nullable || !mappedManagedColumnMatches(table, keyProperty, key) || !mappedUniqueKey(table) {
			return nil, problem(422, "source_drift", "已纳管目标的主键结构不一致")
		}
		if table.tenantColumn != "" {
			tenant, exists := table.column(table.tenantColumn)
			if !exists || tenant.Nullable || tenant.DataType != "string" {
				return nil, problem(422, "source_drift", "已纳管目标的租户隔离列不一致")
			}
		}
	} else {
		create := "CREATE TABLE " + table.qualified() + " (" + strings.Join(columns, ",") + ")"
		if table.source.Driver == "mysql" {
			create += " ENGINE=InnoDB ROW_FORMAT=DYNAMIC DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin COMMENT='" + mappedOwner(d) + "'"
		}
		statements = append(statements, create)
		if table.source.Driver == "postgresql" {
			statements = append(statements, "COMMENT ON TABLE "+table.qualified()+" IS '"+mappedOwner(d)+"'")
		}
	}
	expectedIndexes := map[string]bool{}
	for _, index := range d.Schema.Indexes {
		target, fields, err := mappedIndexTable(tables, index)
		if err != nil {
			return nil, err
		}
		if target != table {
			continue
		}
		name := physical("ix_", index.ID)
		expectedIndexes[name] = true
		found := false
		for _, actual := range table.catalog.Indexes {
			if actual.Name == name {
				if actual.Unique != index.Unique || actual.Type != index.Type || !reflect.DeepEqual(actual.Columns, fields) || index.Type == "fulltext" && (actual.LookupDisabled || actual.Predicate != "") {
					return nil, problem(422, "source_drift", "已纳管目标索引与当前定义不一致")
				}
				if index.Type == "fulltext" {
					if err := verifyForwardFulltextIndex(ctx, table.db, table, name, fields[0]); err != nil {
						return nil, err
					}
				}
				found = true
			}
		}
		if !found {
			quoted := []string{}
			for _, field := range fields {
				quoted = append(quoted, table.quoted(field))
			}
			unique := ""
			if index.Unique {
				unique = "UNIQUE "
			}
			parser := ""
			if index.Type == "fulltext" {
				if table.source.Driver != "mysql" {
					return nil, problem(422, "search_storage_unsupported", "外部全文索引仅支持MySQL单主表")
				}
				unique, parser = "FULLTEXT ", " WITH PARSER ngram"
			}
			statements = append(statements, "CREATE "+unique+"INDEX "+table.quoted(name)+" ON "+table.qualified()+" ("+strings.Join(quoted, ",")+")"+parser)
		}
	}
	if table.exists {
		for _, actual := range table.catalog.Indexes {
			if !actual.Primary && !expectedIndexes[actual.Name] {
				return nil, problem(422, "source_drift", "目标表出现未登记索引，请先核对结构漂移")
			}
		}
	}
	return statements, nil
}

func validateReverseIndexes(d c.Definition, tables []*mappedTable) error {
	for _, index := range d.Schema.Indexes {
		table, fields, err := mappedIndexTable(tables, index)
		if err != nil {
			return err
		}
		matched := false
		for _, actual := range table.catalog.Indexes {
			if (index.Type != "fulltext" || !actual.LookupDisabled) && actual.Type == index.Type && actual.Predicate == "" && actual.Unique == index.Unique && reflect.DeepEqual(actual.Columns, fields) {
				matched = true
				break
			}
		}
		if !matched {
			return problem(409, "source_drift", "反向映射索引未在来源表中找到相同字段及唯一约束")
		}
	}
	return nil
}

// Sources commit independently. Check every step under the platform gate
// lock before opening admission, including on an already active replay.
func (h *handler) activatePostgresMapping(ctx context.Context, current c.CurrentDefinition, req c.ActivateRequest) error {
	d := current.Definition
	if d.ID != req.DefinitionID || !uuidPattern.MatchString(req.OperationID) {
		return pgPublicationConflict()
	}
	if err := validatePostgresMappedSchema(d); err != nil {
		return err
	}
	return h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		g, err := h.readMappedPublicationGate(ctx, tx, d, true)
		if err != nil {
			return err
		}
		if g == nil || g.operation != req.OperationID || g.digest != req.Digest || g.status != "prepared" && g.status != "ready" {
			return pgPublicationConflict()
		}
		var prepared c.Definition
		if json.Unmarshal([]byte(g.raw), &prepared) != nil || digest(prepared) != g.digest || prepared.ID != d.ID || prepared.TenantID != d.TenantID ||
			prepared.Schema == nil || prepared.Schema.StorageBinding == nil || storageSignature(prepared) != g.signature || storageSignature(d) != g.signature {
			return pgPublicationConflict()
		}
		tables, err := h.mappedTables(ctx, d, false)
		if err != nil {
			return err
		}
		defer closeMappedTables(tables)
		if err := h.verifyPostgresMappedSteps(ctx, tx, d, req.OperationID, tables, false); err != nil {
			return err
		}
		if err := validateCurrentMappedCatalog(ctx, current, tables); err != nil {
			return err
		}
		if len(tables) > 1 {
			if err := checkPostgresProjectionGate(ctx, d, tables, false); err != nil {
				return err
			}
		} else if err := activateSourceWriteGate(ctx, current, req, tables); err != nil {
			return err
		}
		const ready = "UPDATE af_data_gates SET status='ready' WHERE tenant_id=? AND definition_id=? AND operation_id=? AND digest=?"
		return h.recordMappedProgress(ctx, tx, ready, d.TenantID, d.ID, req.OperationID, req.Digest)
	})
}

type mappedPublicationGate struct {
	operation, status, digest, previous, raw, signature string
	baseline                                            *c.Definition
}

// The platform transaction owns admission. A preview never locks a gate or
// reserves a target. Preparation repeats the checks under the exclusive lock.
func (h *handler) readMappedPublicationGate(ctx context.Context, tx *sql.Tx, d c.Definition, lock bool) (*mappedPublicationGate, error) {
	var reader relocationGateReader = h.cfg.Engine.DB()
	if tx != nil {
		reader = tx
	}
	query := "SELECT operation_id,status,digest,previous_digest,definition,storage_signature FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
	if lock {
		query += " FOR UPDATE"
	}
	var g mappedPublicationGate
	err := reader.QueryRowContext(ctx, h.platformBind(query), d.TenantID, d.ID).Scan(&g.operation, &g.status, &g.digest, &g.previous, &g.raw, &g.signature)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if tx != nil {
		if reserved := rejectPlatformFamilyReservation(ctx, tx, d.TenantID, d.ID, h.platformPostgres()); reserved != nil {
			return nil, reserved
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &g, nil
}

func (g *mappedPublicationGate) check(req c.PrepareRequest, preview, postgres bool) error {
	checkPrevious := !preview || postgres && req.PreviousDigest != ""
	if g == nil {
		if checkPrevious && req.PreviousDigest != "" {
			return problem(409, "publication_conflict", "旧映射不存在")
		}
		return nil
	}
	if !preview && g.operation == req.OperationID {
		if g.digest != req.Digest || g.raw != mappedDefinitionJSON(req.Definition) {
			return problem(409, "publication_conflict", "相同发布操作不能改变映射内容")
		}
		if postgres && (g.previous != req.PreviousDigest || g.signature != storageSignature(req.Definition) ||
			g.status != "preparing" && g.status != "prepared" && g.status != "ready") {
			return pgPublicationConflict()
		}
		return nil
	}
	if preview && g.status != "ready" {
		return problem(409, "publication_busy", "映射正在生效，请先恢复原操作")
	}
	if g.status != "ready" || checkPrevious && g.digest != req.PreviousDigest {
		return problem(409, "publication_conflict", "当前映射摘要已改变或其他操作尚未恢复")
	}
	var old c.Definition
	if json.Unmarshal([]byte(g.raw), &old) != nil || postgres && (old.ID != req.Definition.ID ||
		old.TenantID != req.Definition.TenantID || old.Kind != c.KindSchema || old.Schema == nil ||
		digest(old) != g.digest || storageSignature(old) != g.signature) {
		return problem(500, "mapping_corrupt", "无法核对当前映射")
	}
	if err := mappedCompatibleUpdate(old, req.Definition); err != nil {
		return err
	}
	g.baseline = &old
	return nil
}

// mappedCompatibleUpdate preserves the primary binding and each existing
// field's location. Select those tables from the resolved candidate so newly
// appended tables don't need steps in the previous operation.
func (h *handler) checkPostgresMappedChange(ctx context.Context, tx *sql.Tx, g *mappedPublicationGate, d c.Definition, tables []*mappedTable) error {
	fromSingle := false
	if g != nil && g.baseline != nil {
		fields := make(map[string]bool, len(g.baseline.Schema.Properties))
		for _, p := range g.baseline.Schema.Properties {
			fields[p.ID] = true
		}
		previous := []*mappedTable{tables[0]}
		for _, table := range tables[1:] {
			for _, p := range table.properties {
				if fields[p.ID] {
					previous = append(previous, table)
					break
				}
			}
		}
		if err := h.verifyPostgresMappedSteps(ctx, tx, d, g.operation, previous, false); err != nil {
			return err
		}
		for _, table := range previous {
			if !table.exists {
				return problem(409, "source_drift", "已发布的来源表缺失，不能通过模型变更重新建表")
			}
		}
		fromSingle = len(previous) == 1
	}
	return checkPostgresProjectionGate(ctx, d, tables, fromSingle)
}

func (h *handler) previewMapped(ctx context.Context, req c.PrepareRequest) (c.PrepareResult, error) {
	result := c.PrepareResult{OperationID: req.OperationID, Status: "preview", Statements: []string{}}
	var g *mappedPublicationGate
	var err error
	check := func(tx *sql.Tx) error {
		g, err = h.readMappedPublicationGate(ctx, tx, req.Definition, false)
		if err != nil {
			return err
		}
		return g.check(req, true, h.platformPostgres())
	}
	if h.platformPostgres() {
		err = h.cfg.Engine.WithTx(ctx, check)
	} else {
		err = check(nil)
	}
	if err != nil {
		return result, err
	}
	tables, err := h.mappedTables(ctx, req.Definition, req.Definition.Schema.Mode == "schema_2_db")
	if err != nil {
		return result, err
	}
	defer closeMappedTables(tables)
	if h.platformPostgres() {
		if err := h.checkPostgresMappedChange(ctx, nil, g, req.Definition, tables); err != nil {
			return result, err
		}
	}
	if err := verifyForwardFulltextBaseline(ctx, req, tables, g, false, ""); err != nil {
		return result, err
	}
	result.Statements, err = mappedPublicationPlan(ctx, req.Definition, tables)
	return result, err
}

func mappedPublicationPlan(ctx context.Context, d c.Definition, tables []*mappedTable) ([]string, error) {
	statements := []string{}
	if d.Schema.Mode == "db_2_schema" {
		if err := validateMappedCatalog(tables); err != nil {
			return nil, err
		}
		return statements, validateReverseIndexes(d, tables)
	}
	for _, table := range tables {
		plan, err := mappedTablePlan(ctx, d, tables, table)
		if err != nil {
			return nil, err
		}
		statements = append(statements, plan...)
	}
	return statements, nil
}

func (h *handler) prepareMapped(ctx context.Context, req c.PrepareRequest) (result c.PrepareResult, failure error) {
	result = c.PrepareResult{OperationID: req.OperationID, Status: "prepared", Statements: []string{}}
	postgres := h.platformPostgres()
	recorded, err := h.readMappedPublicationGate(ctx, nil, req.Definition, false)
	if err != nil {
		return result, err
	}
	// Distinguish conflicting requests from recoverable failures of the
	// original operation before opening or blocking an external source.
	if postgres {
		if err := recorded.check(req, false, postgres); err != nil {
			return result, err
		}
	}
	resuming := recorded != nil && recorded.operation == req.OperationID
	closed := resuming && recorded.status != "ready"
	defer func() {
		if failure != nil && closed {
			failure = fmt.Errorf("mapped preparation requires recovery: %s", failure.Error())
		} else if failure != nil {
			var invalid *apiError
			if errors.As(failure, &invalid) && (invalid.status == 403 || invalid.status == 404 || invalid.status == 409 && invalid.code != "publication_conflict" && invalid.code != "publication_busy") {
				// A rejected draft must remain editable. Metadata can release a
				// newly started publication only for a 400/422 preflight rejection.
				failure = problem(422, invalid.code, invalid.message)
			}
		}
	}()
	tables, err := h.mappedTables(ctx, req.Definition, req.Definition.Schema.Mode == "schema_2_db")
	if err != nil {
		return result, err
	}
	defer closeMappedTables(tables)
	// A fixed source connection and source-local lock serialize concurrent
	// recoveries of managed FULLTEXT DDL; normal mapped paths are unchanged.
	var fulltextConn *sql.Conn
	if req.Definition.Schema.Mode == "schema_2_db" && hasFulltext(req.Definition.Schema) {
		var release func()
		fulltextConn, release, err = lockMappedFulltext(ctx, tables[0])
		if err != nil {
			return result, err
		}
		defer release()
		if catalog, readErr := readSourceTable(ctx, tables[0].db, tables[0].source, tables[0].namespace, tables[0].name); readErr == nil {
			tables[0].catalog, tables[0].exists = catalog, true
		} else {
			var absent *apiError
			if !errors.As(readErr, &absent) || absent.status != 404 {
				return result, readErr
			}
			tables[0].exists = false
		}
	}
	plan, err := mappedPublicationPlan(ctx, req.Definition, tables)
	if err != nil {
		return result, err
	}
	if postgres && resuming && recorded.status != "preparing" && len(plan) != 0 {
		return result, problem(409, "source_drift", "已完成的映射与来源结构不一致，不能通过重放重新执行迁移")
	}
	blockSource := func(previous *mappedPublicationGate) error {
		sourceClosed, err := h.blockMappedWriteGate(ctx, req, tables, previous, fulltextConn)
		closed = closed || sourceClosed
		return err
	}
	if !postgres {
		if err := blockSource(recorded); err != nil {
			return result, err
		}
	}
	completed := ""
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if postgres {
			// Share the managed Schema lock even when no gate row exists yet.
			if err := pgLockPublication(ctx, tx, tableName(req.Definition.ID)); err != nil {
				return err
			}
		}
		// Source updates acquire the same locks before checking references. Once
		// a gate is recorded they cannot redirect its stable source identities.
		sourceIDs := map[string]string{}
		for _, table := range tables {
			// SQLite registrations are immutable deployment configuration.
			if table.source.Driver == "sqlite" {
				continue
			}
			sourceIDs[table.source.ID] = table.source.ETag
		}
		ordered := []string{}
		for id := range sourceIDs {
			ordered = append(ordered, id)
		}
		sort.Strings(ordered)
		for _, id := range ordered {
			var etag string
			if err := tx.QueryRowContext(ctx, h.platformBind("SELECT etag FROM af_data_sources WHERE tenant_id=? AND id=? FOR UPDATE"), req.Definition.TenantID, id).Scan(&etag); err != nil {
				return err
			}
			if etag != sourceIDs[id] {
				return problem(409, "source_changed", "数据源配置已改变，请重新预览并发布")
			}
		}
		if req.Definition.Schema.Mode == "schema_2_db" {
			orderedTargets := []string{}
			for _, table := range tables {
				namespace, name := table.namespace, table.name
				if table.source.Driver == "mysql" {
					namespace, name = strings.ToLower(namespace), strings.ToLower(name)
				}
				key := digest([]string{endpointKey(table.source), namespace, name})
				orderedTargets = append(orderedTargets, key)
			}
			sort.Strings(orderedTargets)
			claim := "INSERT INTO af_data_mapped_targets (target_key,tenant_id,definition_id) VALUES (?,?,?)"
			if postgres {
				claim += " ON CONFLICT (target_key) DO NOTHING"
			} else {
				claim += " ON DUPLICATE KEY UPDATE target_key=target_key"
			}
			for _, key := range orderedTargets {
				if _, err := tx.ExecContext(ctx, h.platformBind(claim), key, req.Definition.TenantID, req.Definition.ID); err != nil {
					return err
				}
				var tenant, definition string
				if err := tx.QueryRowContext(ctx, h.platformBind("SELECT tenant_id,definition_id FROM af_data_mapped_targets WHERE target_key=? FOR UPDATE"), key).Scan(&tenant, &definition); err != nil {
					return err
				}
				if tenant != req.Definition.TenantID || definition != req.Definition.ID {
					return problem(422, "target_owned", "目标物理表已由另一模型纳管或预留，请选择不同表名")
				}
			}
		}
		g, err := h.readMappedPublicationGate(ctx, tx, req.Definition, true)
		if err != nil {
			return err
		}
		if err := g.check(req, false, postgres); err != nil {
			return err
		}
		if postgres {
			if err := h.checkPostgresMappedChange(ctx, tx, g, req.Definition, tables); err != nil {
				return err
			}
		}
		replay := g != nil && g.operation == req.OperationID
		switch {
		case g == nil:
			const insert = "INSERT INTO af_data_gates (tenant_id,definition_id,digest,previous_digest,operation_id,status,definition,storage_signature) VALUES (?,?,?,?,?,'preparing',?,?)"
			_, err = tx.ExecContext(ctx, h.platformBind(insert), req.Definition.TenantID, req.Definition.ID, req.Digest, req.PreviousDigest, req.OperationID, mappedDefinitionJSON(req.Definition), storageSignature(req.Definition))
		case !replay:
			const update = "UPDATE af_data_gates SET digest=?,previous_digest=?,operation_id=?,status='preparing',definition=?,storage_signature=? WHERE tenant_id=? AND definition_id=?"
			_, err = tx.ExecContext(ctx, h.platformBind(update), req.Digest, req.PreviousDigest, req.OperationID, mappedDefinitionJSON(req.Definition), storageSignature(req.Definition), req.Definition.TenantID, req.Definition.ID)
		case g.status == "ready" || postgres && g.status == "prepared":
			completed = g.status
		}
		if postgres && postgresErrorCode(err) == "23505" {
			// operation_id is unique across all platform gates.
			return pgPublicationConflict()
		}
		if err != nil {
			return err
		}
		if err := h.reserveMappedSteps(ctx, tx, req, tables, replay, completed != ""); err != nil {
			return err
		}
		// PostgreSQL checks all claims, including operation ID conflicts,
		// before draining the source. No source DDL runs until commit.
		if postgres && completed == "" {
			// Pass the locked pre-update gate. The transaction now sees the
			// candidate, which cannot prove its own FULLTEXT baseline.
			return blockSource(g)
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	closed = true
	if completed != "" {
		result.Status = completed
		return result, nil
	}
	// Every failure after closing admission is recoverable and must remain 5xx,
	// including catalog changes: Metadata must not release the operation guard.
	if !postgres {
		return h.applyMappedPlan(ctx, h.cfg.Engine.DB(), req, tables, fulltextConn, result)
	}
	// The preparing gate is now durable. Hold its row lock across catalog
	// refresh, external DDL and progress recording so concurrent retries cannot
	// both run a stale plan. The source commits independently of this transaction.
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		g, err := h.readMappedPublicationGate(ctx, tx, req.Definition, true)
		if err != nil {
			return err
		}
		if g == nil || g.operation != req.OperationID {
			return pgPublicationConflict()
		}
		if err := g.check(req, false, true); err != nil {
			return err
		}
		// The reservation transaction released its locks. Recheck the entire
		// operation before the first independent source commit or replay.
		if err := h.verifyPostgresMappedSteps(ctx, tx, req.Definition, req.OperationID, tables, g.status == "preparing"); err != nil {
			return err
		}
		if g.status != "preparing" {
			result.Status = g.status
			return nil
		}
		result, err = h.applyMappedPlan(ctx, tx, req, tables, fulltextConn, result)
		return err
	})
	return result, err
}

func (h *handler) reserveMappedSteps(ctx context.Context, tx *sql.Tx, req c.PrepareRequest, tables []*mappedTable, replay, completed bool) error {
	const step = " INTO af_data_mapped_steps (tenant_id,operation_id,table_key,definition_id,status) VALUES (?,?,?,?,'pending')"
	postgres := h.platformPostgres()
	// PostgreSQL creates the gate and all pending steps atomically. A retry
	// must never recreate a missing step, even while the gate is preparing.
	if !postgres || !replay {
		insert := "INSERT IGNORE" + step
		if postgres {
			insert = "INSERT" + step + " ON CONFLICT (tenant_id,operation_id,table_key) DO NOTHING"
		}
		for _, table := range tables {
			if err := h.recordMappedProgress(ctx, tx, insert, req.Definition.TenantID, req.OperationID, digest(table.locator()), req.Definition.ID); err != nil {
				return err
			}
		}
	}
	if !postgres {
		return nil
	}
	return h.verifyPostgresMappedSteps(ctx, tx, req.Definition, req.OperationID, tables, !completed)
}

// The step primary key omits definition_id. Match the exact set of resolved
// source, namespace and table identities, not just the number of rows.
func (h *handler) verifyPostgresMappedSteps(ctx context.Context, tx *sql.Tx, d c.Definition, operation string, tables []*mappedTable, preparing bool) error {
	expected := make(map[string]bool, len(tables))
	for _, table := range tables {
		expected[digest(table.locator())] = true
	}
	lookup := "SELECT table_key,definition_id,status FROM af_data_mapped_steps WHERE tenant_id=$1 AND operation_id=$2"
	var reader relocationQueryer = tx
	if tx == nil {
		reader = h.cfg.Engine.DB() // Preview never locks or reserves steps.
	} else {
		lookup += " FOR UPDATE"
	}
	rows, err := reader.QueryContext(ctx, lookup, d.TenantID, operation)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, definition, status string
		if err := rows.Scan(&key, &definition, &status); err != nil {
			return err
		}
		if !expected[key] || definition != d.ID || status != "prepared" && !(preparing && status == "pending") {
			return pgPublicationConflict()
		}
		delete(expected, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(expected) != 0 {
		return pgPublicationConflict()
	}
	return nil
}

type mappedPublicationExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (h *handler) recordMappedProgress(ctx context.Context, platform mappedPublicationExecutor, statement string, args ...any) error {
	updated, err := platform.ExecContext(ctx, h.platformBind(statement), args...)
	// MySQL can report zero changed rows on an idempotent update. PostgreSQL
	// counts matched rows, so a missing step or displaced gate is a conflict.
	if err != nil || !h.platformPostgres() {
		return err
	}
	n, err := updated.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return pgPublicationConflict()
	}
	return nil
}

func (h *handler) applyMappedPlan(ctx context.Context, platform mappedPublicationExecutor, req c.PrepareRequest, tables []*mappedTable, fulltextConn *sql.Conn, result c.PrepareResult) (c.PrepareResult, error) {
	for _, table := range tables {
		if req.Definition.Schema.Mode == "schema_2_db" {
			catalog, err := readSourceTable(ctx, table.db, table.source, table.namespace, table.name)
			if err == nil {
				table.catalog, table.exists = catalog, true
			} else {
				var failure *apiError
				if !errors.As(err, &failure) || failure.status != 404 {
					return result, fmt.Errorf("resume source table: %w", err)
				}
				table.exists = false
			}
			plan, err := mappedTablePlan(ctx, req.Definition, tables, table)
			if err != nil {
				return result, fmt.Errorf("resume mapped plan: %w", err)
			}
			if table.source.Driver == "postgresql" {
				tx, err := table.db.BeginTx(ctx, nil)
				if err != nil {
					return result, fmt.Errorf("begin source migration: %w", err)
				}
				for _, statement := range plan {
					if _, err = tx.ExecContext(ctx, statement); err != nil {
						_ = tx.Rollback()
						return result, fmt.Errorf("apply source migration: %w", err)
					}
				}
				if err = tx.Commit(); err != nil {
					return result, fmt.Errorf("commit source migration: %w", err)
				}
			} else {
				for _, statement := range plan {
					var executor mappedPublicationExecutor = table.db
					if fulltextConn != nil {
						executor = fulltextConn
					}
					if _, err = executor.ExecContext(ctx, statement); err != nil {
						return result, fmt.Errorf("apply source migration: %w", err)
					}
				}
			}
			result.Statements = append(result.Statements, plan...)
		}
		catalog, err := readSourceTable(ctx, table.db, table.source, table.namespace, table.name)
		if err != nil {
			return result, fmt.Errorf("verify source table: %w", err)
		}
		table.catalog, table.exists = catalog, true
		if req.Definition.Schema.Mode == "schema_2_db" {
			remaining, err := mappedTablePlan(ctx, req.Definition, tables, table)
			if err != nil || len(remaining) != 0 {
				return result, sourceStorageError("来源迁移尚未完整验证，请恢复同一发布")
			}
		}
		if hasFulltext(req.Definition.Schema) {
			if err := verifyMappedFulltext(ctx, table.db, req.Definition, table); err != nil {
				return result, fmt.Errorf("verify mapped fulltext: %w", err)
			}
		}
		const progress = "UPDATE af_data_mapped_steps SET status='prepared' WHERE tenant_id=? AND operation_id=? AND table_key=? AND definition_id=? AND status IN ('pending','prepared')"
		if err := h.recordMappedProgress(ctx, platform, progress, req.Definition.TenantID, req.OperationID, digest(table.locator()), req.Definition.ID); err != nil {
			return result, fmt.Errorf("record mapped progress: %w", err)
		}
	}
	if err := validateMappedCatalog(tables); err != nil {
		return result, fmt.Errorf("verify mapped catalogs: %w", err)
	}
	if req.Definition.Schema.Mode == "db_2_schema" {
		if err := validateReverseIndexes(req.Definition, tables); err != nil {
			return result, fmt.Errorf("verify mapped indexes: %w", err)
		}
	}
	const prepare = "UPDATE af_data_gates SET status='prepared' WHERE tenant_id=? AND definition_id=? AND operation_id=? AND digest=? AND status IN ('preparing','prepared')"
	if err := h.recordMappedProgress(ctx, platform, prepare, req.Definition.TenantID, req.Definition.ID, req.OperationID, req.Digest); err != nil {
		return result, fmt.Errorf("record mapped prepare: %w", err)
	}
	return result, nil
}
