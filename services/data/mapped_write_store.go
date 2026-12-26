package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type mappedMutationStore struct {
	tx               *sql.Tx
	table            *mappedTable
	p                c.Principal
	current          c.CurrentDefinition
	state            mappedWriteState
	h                *handler
	platformTx       *sql.Tx
	recheckRelations []func(context.Context) error
}

func (s *mappedMutationStore) sourcePostgres() bool {
	return s != nil && s.table != nil && s.table.source.Driver == "postgresql"
}

// Tx and postgres select the connection and dialect for bound predicates
// and upsert comparisons. Preserve MySQL comparisons on MySQL sources and
// on MySQL platforms with PostgreSQL sources. All source I/O uses s.tx.
func (s *mappedMutationStore) Tx() *sql.Tx {
	if s.sourcePostgres() || s.table.source.Driver == "sqlite" {
		return s.platformTx
	}
	return s.tx
}

func (s *mappedMutationStore) postgres() bool {
	return (s.sourcePostgres() || s.table.source.Driver == "sqlite") && s.h != nil && s.h.platformPostgres()
}

func (s *mappedMutationStore) Stamp(item c.Instance) (c.Instance, error) {
	return stampMappedInstance(s.state.secret, s.current, item)
}

func (h *handler) withMappedMutationStore(ctx context.Context, p c.Principal, current c.CurrentDefinition, fn func(mutationStore) error) error {
	return h.withMappedMutationTx(ctx, nil, p, current, func(store *mappedMutationStore) error { return fn(store) })
}

// A CSV worker supplies its own platform transaction so that the job row and
// mapping gate remain locked until after the source transaction commits.
func (h *handler) withMappedMutationTx(ctx context.Context, platformTx *sql.Tx, p c.Principal, current c.CurrentDefinition, fn func(*mappedMutationStore) error) error {
	tables, err := h.mappedTablesForWrite(ctx, current.Definition)
	if err != nil {
		return err
	}
	defer closeMappedTables(tables)
	if tables[0].source.Driver != "postgresql" {
		if err := validateMappedWriteTable(ctx, current.Definition, tables); err != nil {
			return err
		}
	}
	run := func(platformTx *sql.Tx) error {
		if err := h.gate(ctx, platformTx, p, current); err != nil {
			return err
		}
		tx, err := tables[0].db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if tables[0].source.Driver == "postgresql" {
			// The table can change between discovery and admission. Lock it
			// against DDL before re-reading its physical catalog.
			if _, err := tx.ExecContext(ctx, "LOCK TABLE ONLY "+tables[0].qualified()+" IN ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
			catalog, err := readSourceTable(ctx, tables[0].db, tables[0].source, tables[0].namespace, tables[0].name)
			if err != nil {
				return err
			}
			tables[0].catalog = catalog
			if err := validateMappedWriteTable(ctx, current.Definition, tables); err != nil {
				return err
			}
		}
		if tables[0].source.Driver == "sqlite" {
			if err := validateSQLiteWriteSnapshot(ctx, tx, tables[0]); err != nil {
				return err
			}
			if ok, e := sqliteControlsPresent(ctx, tx); e != nil {
				return e
			} else if !ok {
				return mappedWriteUnsupported("mapped_write_not_initialized")
			}
			if err := validateSQLiteWriteControls(ctx, tx); err != nil {
				return err
			}
		}
		state, enabled, err := readMappedWriteState(ctx, tables[0], current, tx)
		if err != nil {
			return err
		}
		if !enabled {
			return mappedWriteUnsupported("mapped_write_not_initialized")
		}
		store := &mappedMutationStore{tx: tx, table: tables[0], p: p, current: current, state: state, h: h, platformTx: platformTx}
		if err := fn(store); err != nil {
			if store.sourcePostgres() && postgresErrorCode(err) == "23505" {
				return problem(409, "constraint_conflict", "写入与当前唯一约束冲突")
			}
			return err
		}
		for _, check := range store.recheckRelations {
			if err := check(ctx); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	if platformTx != nil {
		return run(platformTx)
	}
	var status, actual string
	const lookup = "SELECT status,digest FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
	err = h.cfg.Engine.DB().QueryRowContext(ctx, h.platformBind(lookup), p.TenantID, current.Definition.ID).Scan(&status, &actual)
	if errors.Is(err, sql.ErrNoRows) {
		return problem(409, "mapping_unavailable", "Schema 物理映射未就绪")
	}
	if err != nil {
		return err
	}
	if status != "ready" || actual != current.ETag {
		return problem(409, "mapping_unavailable", "Schema 正在生效或映射已改变，请重试")
	}
	return h.cfg.Engine.WithTx(ctx, run)
}

func validWriteID(sqlite bool, id string) bool {
	if sqlite {
		n, err := strconv.ParseInt(id, 10, 64)
		return err == nil && strconv.FormatInt(n, 10) == id
	}
	return uuidPattern.MatchString(id) && id == strings.ToLower(id)
}
func sqliteBoundedText(col string) string {
	return fmt.Sprintf("CASE WHEN octet_length(%s)>%d THEN x'00' ELSE %s END", col, c.MaxTextBytes, col)
}
func mappedScanColumn(t *mappedTable, p c.Property) string {
	col := t.quoted(p.Mapping.Column)
	if t.source.Driver == "sqlite" && p.DataType == "text" {
		return sqliteBoundedText(col)
	}
	return col
}
func (s *mappedMutationStore) Lookup(ctx context.Context, match mutationMatch) (c.Instance, bool, error) {
	item := c.Instance{SchemaID: s.current.Definition.ID, Values: map[string]json.RawMessage{}}
	columns := []string{s.table.quoted(s.table.keyColumn)}
	properties := sortedMappedProperties(s.current.Definition.Schema.Properties)
	for _, property := range properties {
		columns = append(columns, mappedScanColumn(s.table, property))
	}
	conditions, args := []string{}, []any{}
	if s.table.tenantColumn != "" {
		partition := crossSourceTenantPredicate(s.table, s.p.TenantID)
		conditions, args = append(conditions, partition.SQL), append(args, partition.Args...)
	}
	if match.ID != "" {
		if !validWriteID(s.table.source.Driver == "sqlite", match.ID) {
			return item, false, problem(422, "invalid_instance_id", "写入目标必须使用规范主键")
		}
		conditions = append(conditions, s.table.quoted(s.table.keyColumn)+"=?")
		args = append(args, match.ID)
	} else {
		if match.Index == nil || !match.Index.Unique {
			return item, false, problem(422, "invalid_match", "upsert需要明确的实例ID或唯一键")
		}
		mark := mappedParameter(s.table.source.Driver)
		for _, fieldID := range match.Index.FieldIDs {
			property, ok := findProperty(s.current.Definition.Schema, fieldID)
			if !ok {
				return item, false, problem(422, "invalid_match", "upsert匹配字段无效")
			}
			value, err := managedFieldValue(property, match.Values[fieldID], s.sourcePostgres())
			if err != nil {
				return item, false, err
			}
			conditions = append(conditions, s.table.quoted(property.Mapping.Column)+"="+mark(property))
			args = append(args, value)
		}
	}
	values, dest := make([]any, len(columns)), make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	query := "SELECT " + strings.Join(columns, ",") + " FROM " + s.table.qualified() + " WHERE " + strings.Join(conditions, " AND ")
	if s.table.source.Driver != "sqlite" {
		query += " FOR UPDATE"
	}
	err := s.tx.QueryRowContext(ctx, sourceBind(s.table.source.Driver, query), args...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return item, false, nil
	}
	if err != nil {
		return item, false, err
	}
	budget := jsonBudget{remaining: c.MaxDataResponseBytes - 1024}
	if err := budget.checkDatabaseRow(values); err != nil {
		return item, false, err
	}
	item.ID, err = mappedDatabaseID(s.table, values[0])
	if err != nil || !validWriteID(s.table.source.Driver == "sqlite", item.ID) {
		return item, false, problem(409, "source_drift", "来源主键不满足受控写入身份约定")
	}
	for i, property := range properties {
		if s.table.source.Driver == "sqlite" && property.DataType == "text" {
			if _, bad := values[i+1].([]byte); bad {
				return item, false, problem(409, "source_drift", "SQLite 文本超出限制")
			}
		}
		raw, err := mappedRawValue(property, values[i+1])
		if err != nil {
			return item, false, err
		}
		item.Values[property.ID] = raw
	}
	item, err = s.Stamp(item)
	return item, true, err
}

func (s *mappedMutationStore) mutationOutcome(result sql.Result, err error) error {
	if err != nil || s.table.source.Driver != "sqlite" {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return problem(409, "write_conflict", "SQLite 写入未命中单行")
	}
	return nil
}
func (s *mappedMutationStore) Insert(ctx context.Context, item c.Instance) error {
	if err := s.checkInsertRelations(ctx, item); err != nil {
		return err
	}
	columns, marks, args := []string{s.table.quoted(s.table.keyColumn)}, []string{"?"}, []any{item.ID}
	if s.table.tenantColumn != "" {
		columns, marks, args = append(columns, s.table.quoted(s.table.tenantColumn)), append(marks, "?"), append(args, s.p.TenantID)
	}
	for _, p := range sortedMappedProperties(s.current.Definition.Schema.Properties) {
		value, err := managedFieldValue(p, item.Values[p.ID], s.sourcePostgres())
		if err != nil {
			return err
		}
		columns, marks, args = append(columns, s.table.quoted(p.Mapping.Column)), append(marks, "?"), append(args, value)
	}
	query := "INSERT INTO " + s.table.qualified() + " (" + strings.Join(columns, ",") + ") VALUES (" + strings.Join(marks, ",") + ")"
	result, err := s.tx.ExecContext(ctx, sourceBind(s.table.source.Driver, query), args...)
	return s.mutationOutcome(result, err)
}

func (s *mappedMutationStore) Update(ctx context.Context, old c.Instance, next c.Instance, changed []string) error {
	if err := s.checkRelationChanges(ctx, old, next, changed); err != nil {
		return err
	}
	if len(changed) == 0 {
		return nil
	}
	sets, args := []string{}, []any{}
	for _, id := range changed {
		p, ok := findProperty(s.current.Definition.Schema, id)
		if !ok {
			return problem(422, "unknown_field", "修改包含未知属性")
		}
		value, err := managedFieldValue(p, next.Values[p.ID], s.sourcePostgres())
		if err != nil {
			return err
		}
		sets, args = append(sets, s.table.quoted(p.Mapping.Column)+"=?"), append(args, value)
	}
	where := s.idPredicate(old.ID)
	result, err := s.tx.ExecContext(ctx, sourceBind(s.table.source.Driver, "UPDATE "+s.table.qualified()+" SET "+strings.Join(sets, ",")+" WHERE "+where.SQL), append(args, where.Args...)...)
	return s.mutationOutcome(result, err)
}

func (s *mappedMutationStore) Delete(ctx context.Context, item c.Instance) error {
	if err := s.checkDeleteRelations(ctx, item); err != nil {
		return err
	}
	where := s.idPredicate(item.ID)
	result, err := s.tx.ExecContext(ctx, sourceBind(s.table.source.Driver, "DELETE FROM "+s.table.qualified()+" WHERE "+where.SQL), where.Args...)
	return s.mutationOutcome(result, err)
}

func (s *mappedMutationStore) idPredicate(id string) sqlPredicate {
	match := sqlPredicate{SQL: s.table.quoted(s.table.keyColumn) + "=?", Args: []any{id}}
	if s.table.tenantColumn != "" {
		partition := crossSourceTenantPredicate(s.table, s.p.TenantID)
		match.SQL += " AND " + partition.SQL
		match.Args = append(match.Args, partition.Args...)
	}
	return match
}

func (s *mappedMutationStore) Receipt(ctx context.Context, operation, key string) (hash, raw string, found bool, err error) {
	err = s.tx.QueryRowContext(ctx, sourceControlSQL(s.table.source.Driver, "SELECT request_hash,response FROM af_source_write_receipts WHERE tenant_id=? AND schema_id=? AND subject_id=? AND operation=? AND request_key=? FOR UPDATE"), s.p.TenantID, s.current.Definition.ID, s.p.Subject, operation, key).Scan(&hash, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return hash, raw, err == nil, err
}

func (s *mappedMutationStore) SaveReceipt(ctx context.Context, operation, key, hash, raw string) error {
	_, err := s.tx.ExecContext(ctx, sourceControlSQL(s.table.source.Driver, "INSERT INTO af_source_write_receipts(tenant_id,schema_id,subject_id,operation,request_key,request_hash,response) VALUES(?,?,?,?,?,?,?)"), s.p.TenantID, s.current.Definition.ID, s.p.Subject, operation, key, hash, raw)
	return err
}

func (s *mappedMutationStore) Emit(ctx context.Context, event string, item c.Instance) error {
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	_, err = s.tx.ExecContext(ctx, sourceControlSQL(s.table.source.Driver, "INSERT INTO af_source_write_outbox(id,tenant_id,schema_id,entity_id,event_type,payload) VALUES(?,?,?,?,?,?)"), c.NewID(), s.p.TenantID, s.current.Definition.ID, item.ID, event, string(raw))
	return err
}
