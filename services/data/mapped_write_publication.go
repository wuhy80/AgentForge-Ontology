package data

import (
	"context"
	"database/sql"
	"errors"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// An additive mapping keeps its primary table. A multi-table candidate is
// read-only, but its primary may still own a single-table write gate. Check
// that identity without changing it. Preparation holds the same platform
// gate lock as InitializeMappedWrites, so initialization cannot race the check.
func checkPostgresProjectionGate(ctx context.Context, d c.Definition, tables []*mappedTable, fromSingle bool) error {
	if len(tables) < 2 {
		return nil
	}
	// New and already read-only projections can use business-only accounts.
	// On a single-to-multi change, lost SELECT privileges must not be taken
	// as evidence that a previously initialized gate is absent.
	if !fromSingle {
		if visible, err := hasMappedWriteControls(ctx, tables[:1]); err != nil || !visible {
			return err
		}
	}
	primary := tables[0]
	const lookup = "SELECT status FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?"
	var status string
	err := primary.db.QueryRowContext(ctx, sourceControlSQL(primary.source.Driver, lookup), d.TenantID, d.ID).Scan(&status)
	if missingSourceControls(err) || errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "ready" {
		return problem(409, "mapped_write_recovery_required", "主表写入尚未恢复，不能切换为多表映射")
	}
	return problem(422, "unsupported_migration", "已初始化写入的单表模型不能直接切换为只读多表映射")
}

// Source mutations hold this same source-local gate lock until their commit.
// Closing it drains admitted source transactions before any physical DDL or
// definition switch. Platform gate locks alone cannot provide that guarantee.
func (h *handler) blockMappedWriteGate(ctx context.Context, req c.PrepareRequest, tables []*mappedTable, previous *mappedPublicationGate, fulltextConn *sql.Conn) (bool, error) {
	checkBaseline := func(allowResume bool, catalog string) error {
		// MySQL closes the source before reserving the platform gate. Reload
		// after acquiring the source lock to observe a concurrent completion.
		if !h.platformPostgres() && req.Definition.Schema.Mode == "schema_2_db" && hasFulltext(req.Definition.Schema) {
			var err error
			previous, err = h.readMappedPublicationGate(ctx, nil, req.Definition, false)
			if err != nil {
				return err
			}
		}
		return verifyForwardFulltextBaseline(ctx, req, tables, previous, allowResume, catalog)
	}
	if visible, err := hasMappedWriteControls(ctx, tables); err != nil || !visible {
		if err != nil {
			return false, err
		}
		return false, checkBaseline(true, "")
	}
	t := tables[0]
	begin := t.db.BeginTx
	if fulltextConn != nil {
		// Named sources allow only two connections. Use the lock holder for
		// this short transaction so the catalog can use the other connection.
		// Commit the gate before running MySQL DDL on the same session.
		begin = fulltextConn.BeginTx
	}
	tx, err := begin(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if t.source.Driver == "sqlite" {
		if e := validateSQLiteWriteControls(ctx, tx); e != nil {
			return false, e
		}
	}
	var actual, status, operation, key, catalog string
	err = tx.QueryRowContext(ctx, sourceControlSQL(t.source.Driver, "SELECT definition_digest,status,operation_id,table_key,catalog_signature FROM af_source_write_gates WHERE tenant_id=? AND schema_id=? FOR UPDATE"), req.Definition.TenantID, req.Definition.ID).Scan(&actual, &status, &operation, &key, &catalog)
	if missingSourceControls(err) || errors.Is(err, sql.ErrNoRows) {
		return false, checkBaseline(true, "")
	}
	if err != nil {
		return false, err
	}
	if t.source.Driver == "sqlite" {
		if e := validateSQLiteWriteSnapshot(ctx, tx, t); e != nil {
			return false, e
		}
	}
	if key != mappedWriteTableKey(t) {
		return false, problem(409, "mapped_write_recovery_required", "来源写入绑定无法与当前发布核对")
	}
	if actual == req.Digest && operation == req.OperationID {
		if status != "blocked" && status != "ready" {
			return false, problem(409, "mapped_write_recovery_required", "来源写入gate状态无法与原发布核对")
		}
		return status != "ready", tx.Commit()
	}
	if status != "ready" || actual != req.PreviousDigest {
		return false, problem(409, "mapped_write_recovery_required", "来源存在尚未恢复的写入或模型切换")
	}
	// This check runs after the source gate lock drained admitted mutations,
	// while the old ready identity is still unchanged. Replays of the same
	// blocked operation take the earlier recovery branch instead.
	if req.Definition.Schema.Mode == "schema_2_db" && hasFulltext(req.Definition.Schema) && len(catalog) != 64 {
		return false, problem(422, "source_drift", "原来源目录签名不完整，不能登记新的全文发布")
	}
	if err := checkBaseline(false, catalog); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, sourceControlSQL(t.source.Driver, "UPDATE af_source_write_gates SET status='blocked',definition_digest=?,operation_id=? WHERE tenant_id=? AND schema_id=?"), req.Digest, req.OperationID, req.Definition.TenantID, req.Definition.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// Called only after Metadata has committed the same current definition and the
// platform publication row has been verified as prepared for this operation.
// Failure keeps platform admission closed; a retry recovers the same operation.
func (h *handler) activateMappedWriteGate(ctx context.Context, current c.CurrentDefinition, req c.ActivateRequest) error {
	if current.Definition.Schema == nil || current.Definition.Schema.StorageBinding == nil {
		return nil
	}
	tables, err := h.mappedTables(ctx, current.Definition, false)
	if err != nil {
		return err
	}
	defer closeMappedTables(tables)
	return activateSourceWriteGate(ctx, current, req, tables)
}

func activateSourceWriteGate(ctx context.Context, current c.CurrentDefinition, req c.ActivateRequest, tables []*mappedTable) error {
	if visible, err := hasMappedWriteControls(ctx, tables); err != nil || !visible {
		return err
	}
	t := tables[0]
	var exists int
	err := t.db.QueryRowContext(ctx, sourceControlSQL(t.source.Driver, "SELECT COUNT(*) FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?"), current.Definition.TenantID, current.Definition.ID).Scan(&exists)
	if missingSourceControls(err) || err == nil && exists == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if err := validateMappedWriteTable(ctx, current.Definition, tables); err != nil {
		return err
	}
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if t.source.Driver == "sqlite" {
		if e := validateSQLiteWriteControls(ctx, tx); e != nil {
			return e
		}
	}
	if t.source.Driver == "sqlite" {
		if e := validateSQLiteWriteSnapshot(ctx, tx, t); e != nil {
			return e
		}
	}
	var actual, operation, status, key string
	err = tx.QueryRowContext(ctx, sourceControlSQL(t.source.Driver, "SELECT definition_digest,operation_id,status,table_key FROM af_source_write_gates WHERE tenant_id=? AND schema_id=? FOR UPDATE"), current.Definition.TenantID, current.Definition.ID).Scan(&actual, &operation, &status, &key)
	if err != nil {
		return err
	}
	if actual != req.Digest || operation != req.OperationID || (status != "blocked" && status != "ready") || key != mappedWriteTableKey(t) {
		return problem(409, "mapped_write_recovery_required", "来源写入gate不属于当前已准备的模型操作")
	}
	if _, err := tx.ExecContext(ctx, sourceControlSQL(t.source.Driver, "UPDATE af_source_write_gates SET status='ready',catalog_signature=? WHERE tenant_id=? AND schema_id=?"), t.catalog.Signature, current.Definition.TenantID, current.Definition.ID); err != nil {
		return err
	}
	return tx.Commit()
}
