package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type mappedCSVTarget struct {
	SourceID string `json:"sourceId"`
	Identity string `json:"identity"`
}

func (h *handler) mappedCSVTarget(ctx context.Context, current c.CurrentDefinition) (*mappedCSVTarget, error) {
	tables, err := h.mappedTablesForWrite(ctx, current.Definition)
	if err != nil {
		return nil, err
	}
	defer closeMappedTables(tables)
	if err := validateMappedWriteTable(ctx, current.Definition, tables); err != nil {
		return nil, err
	}
	state, ready, err := readMappedWriteState(ctx, tables[0], current, nil)
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, mappedWriteUnsupported("mapped_write_not_initialized")
	}
	return &mappedCSVTarget{SourceID: tables[0].source.ID, Identity: digest(state.secret)}, nil
}

type mappedCSVChunk struct {
	target       mappedCSVTarget
	schema, etag string
	key, hash    string
	rows         []c.TransactionOperation
	hasLinks     bool
}

const csvStepMatch = " WHERE tenant_id=? AND subject_id=? AND id=? AND next_chunk=? AND revision=?"

const csvReceiptOperation = "csv-import-create"
const csvCommittedReceipt = `{"committed":true}`

// Recovery reads only the receipt namespace on the original initialized source.
// Taking the source gate first also waits for an earlier ambiguous COMMIT.
func (h *handler) mappedCSVCommitted(ctx context.Context, p c.Principal, target mappedCSVTarget, schema, key, hash string) (bool, error) {
	db, source, err := h.openSource(ctx, p.TenantID, target.SourceID)
	if err != nil {
		return false, err
	}
	defer db.Close()
	if source.Driver != "mysql" && source.Driver != "postgresql" || source.TenantIsolation != "dedicated" && source.TenantIsolation != "column" {
		return false, errors.New("CSV receipt source identity changed")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	secret, err := mappedIdentitySecret(ctx, tx, source, p.TenantID, true)
	if err != nil {
		return false, err
	}
	if digest(secret) != target.Identity {
		return false, errors.New("CSV receipt source identity changed")
	}
	var marker int
	if err := tx.QueryRowContext(ctx, sourceControlSQL(source.Driver, "SELECT 1 FROM af_source_write_gates WHERE tenant_id=? AND schema_id=? FOR UPDATE"), p.TenantID, schema).Scan(&marker); err != nil {
		return false, err
	}
	var actual, response string
	err = tx.QueryRowContext(ctx, sourceControlSQL(source.Driver, `SELECT request_hash,response FROM af_source_write_receipts
 WHERE tenant_id=? AND schema_id=? AND subject_id=? AND operation=? AND request_key=?`), p.TenantID, schema, p.Subject, csvReceiptOperation, key).Scan(&actual, &response)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err == nil && (actual != hash || response != csvCommittedReceipt) {
		return false, errors.New("invalid mapped CSV receipt")
	}
	return err == nil, err
}

func (h *handler) processMappedCSV(ctx context.Context, p c.Principal, id string, index, revision int, target csvChunkTarget, rows []c.TransactionOperation) error {
	args := []any{p.TenantID, p.Subject, id, index, revision}
	chunk := mappedCSVChunk{
		key:      fmt.Sprintf("csv-job:%s:%d:%d", id, index, revision),
		target:   *target.Mapped,
		schema:   target.SchemaID,
		etag:     target.ETag,
		hasLinks: len(target.Links) != 0,
	}
	process := func(ctx context.Context) error {
		if len(rows) != 0 {
			chunk.rows = rows
			chunk.hash = digest(chunk.rows)
			// Persist intent before writing. Cancellation can now discard the
			// upload while retaining enough information to reconcile a commit.
			intent := "UPDATE af_data_csv_imports SET mapped_pending=?" + csvStepMatch +
				" AND mapped_pending='' AND status='queued' AND expires_at>" + h.platformNow()
			_, err := h.cfg.Engine.DB().ExecContext(ctx, h.platformBind(intent), append([]any{chunk.hash}, args...)...)
			if err != nil {
				return err
			}
		}
		return h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
			return h.advanceMappedCSV(ctx, tx, p, chunk, index, args)
		})
	}
	workCtx, stopWork := context.WithTimeout(ctx, dataRequestTimeout)
	err := process(workCtx)
	stopWork()
	if err != nil {
		// Keep the intent on uncertainty and let other jobs make progress.
		retryCtx, stopRetry := context.WithTimeout(ctx, dataRequestTimeout)
		defer stopRetry()
		retry := "UPDATE af_data_csv_imports SET retry_at=" + h.csvRetryAtSQL() + csvStepMatch +
			" AND status IN ('queued','pausing','canceling','expiring')"
		_, retryErr := h.cfg.Engine.DB().ExecContext(retryCtx, h.platformBind(retry), args...)
		return errors.Join(err, retryErr)
	}
	return nil
}

func (h *handler) advanceMappedCSV(ctx context.Context, tx *sql.Tx, p c.Principal, chunk mappedCSVChunk, index int, args []any) error {
	var status, fingerprint, pending string
	var total int
	var expired bool
	var primarySchema, primaryETag string
	now := h.platformNow()
	lookup := "SELECT status,schema_id,schema_etag,fingerprint,mapped_pending,total_chunks,expires_at<=" + now +
		" FROM af_data_csv_imports" + csvStepMatch + " FOR UPDATE"
	err := tx.QueryRowContext(ctx, h.platformBind(lookup), args...).
		Scan(&status, &primarySchema, &primaryETag, &fingerprint, &pending, &total, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if chunk.schema == "" {
		chunk.schema, chunk.etag = primarySchema, primaryETag
	}
	if pending == "" || status != "queued" && status != "pausing" && status != "canceling" && status != "expiring" {
		return nil
	}
	committed, err := h.mappedCSVCommitted(ctx, p, chunk.target, chunk.schema, chunk.key, pending)
	if err != nil {
		return err
	}
	// Reconciliation and a live write share the locked job's checkpoint.
	// For a new write, stage it only after saving the source receipt.
	needsWrite := !committed && status == "queued" && !expired
	staged := false
	checkpoint := func() error {
		next, nextStatus := index, "queued"
		if committed || needsWrite {
			next++
		}
		switch {
		case next == total:
			nextStatus = "succeeded"
		case status == "canceling":
			nextStatus = "canceled"
		case expired || status == "expiring":
			nextStatus = "expired"
		case status == "pausing":
			nextStatus = "paused"
		}
		stmt := "UPDATE af_data_csv_imports SET status=?,mapped_pending='',retry_at=" + now
		switch {
		case nextStatus != "queued" && nextStatus != "paused":
			stmt += ",chunk_data=NULL,fingerprint='',mapped_target=" + h.csvClearAllLinksSQL()
		case next != index:
			stmt += ",mapped_target=" + h.csvClearCurrentLinksSQL()
		}
		// MySQL evaluates assignments left to right. Clear links at the old index.
		stmt += ",next_chunk=?" + csvStepMatch + " AND mapped_pending=?"
		if needsWrite {
			stmt += " AND status='queued' AND expires_at>" + now
		}
		values := append([]any{nextStatus, next}, args...)
		res, err := tx.ExecContext(ctx, h.platformBind(stmt), append(values, pending)...)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return errors.New("mapped CSV step no longer current")
		}
		staged = true
		return nil
	}
	if !needsWrite {
		return checkpoint()
	}
	if pending != chunk.hash || len(chunk.rows) == 0 {
		return errors.New("invalid mapped CSV intent")
	}
	guard := func() error { return h.checkCSVImportSession(ctx, p, fingerprint) }
	err = guard()
	if err == nil {
		err = h.writeMappedCSVChunk(ctx, tx, p, chunk, guard, checkpoint)
	}
	// A source COMMIT error after staging platform progress is uncertain.
	if err == nil || staged {
		return err
	}
	var api *apiError
	if errors.As(err, &api) && (api.status == 429 || h.platformPostgres() && api.code == "transaction_conflict") {
		return err
	}
	failure, safe := transactionFailure(err)
	if !safe {
		return err
	}
	detail, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	failed := "UPDATE af_data_csv_imports SET status='failed',mapped_pending='',error_json=?" + csvStepMatch + " AND mapped_pending=?"
	values := append([]any{detail}, args...)
	_, err = tx.ExecContext(ctx, h.platformBind(failed), append(values, pending)...)
	return err
}

func (h *handler) writeMappedCSVChunk(ctx context.Context, platformTx *sql.Tx, p c.Principal, chunk mappedCSVChunk, guard, progress func() error) error {
	if chunk.hasLinks {
		return problem(422, "import_links_unsupported", "来源映射导入暂不支持附带托管关系")
	}
	if err := validateCSVChunk(chunk.schema, chunk.etag, chunk.rows); err != nil {
		return err
	}
	current, decisions, err := h.prepareMutation(ctx, p, chunk.schema, "create", "check")
	if err != nil {
		return err
	}
	if current.Definition.ID != chunk.schema || current.ETag != chunk.etag || current.Definition.Schema.StorageBinding == nil || current.Definition.Schema.StorageBinding.DataSourceID != chunk.target.SourceID {
		return problem(409, "definition_changed", "导入模型或来源已改变")
	}
	return h.withMappedMutationTx(ctx, platformTx, p, current, func(store *mappedMutationStore) error {
		if digest(store.state.secret) != chunk.target.Identity {
			return problem(409, "source_changed", "导入来源身份已改变")
		}
		// Check again under the same gate as the writes. No public mutation
		// shares this receipt operation.
		actual, receipt, found, err := store.Receipt(ctx, csvReceiptOperation, chunk.key)
		if err != nil {
			return err
		}
		if found {
			if actual != chunk.hash || receipt != csvCommittedReceipt {
				return errors.New("invalid mapped CSV receipt")
			}
			return progress()
		}
		clients, seen := map[string]bool{}, map[string]bool{}
		for _, row := range chunk.rows {
			if !validWriteKey(row.ClientKey) || clients[row.ClientKey] {
				return problem(422, "invalid_client_key", "导入块记录键须有效且唯一")
			}
			clients[row.ClientKey] = true
			cmd, err := normalizeMutationCommand(current, decisions, "create", "check", c.BulkWriteItem{ClientKey: row.ClientKey, Values: row.Values})
			if err == nil {
				_, err = applyMutation(ctx, store, current, mutationRequest{Operation: "create"}, decisions, cmd, seen)
			}
			if err != nil {
				var field *apiError
				if errors.As(err, &field) && field.fieldID != "" {
					return &transactionFieldError{cause: err, clientKey: row.ClientKey}
				}
				return err
			}
		}
		if err := h.recheckMutations(ctx, p, current, decisions); err != nil {
			return err
		}
		if err := guard(); err != nil {
			return err
		}
		if err := store.SaveReceipt(ctx, csvReceiptOperation, chunk.key, chunk.hash, csvCommittedReceipt); err != nil {
			return err
		}
		// Validate the still-live platform transaction while the source gate
		// is held. Platform progress is committed only after the source commit.
		return progress()
	})
}
