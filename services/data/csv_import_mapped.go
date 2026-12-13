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
	tables, err := h.mappedTables(ctx, current.Definition, false)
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

func (h *handler) processMappedCSV(ctx context.Context, p c.Principal, id string, index, revision int, target csvChunkTarget, raw []byte) error {
	args := []any{p.TenantID, p.Subject, id, index, revision}
	chunk := mappedCSVChunk{key: fmt.Sprintf("csv-job:%s:%d:%d", id, index, revision), target: *target.Mapped, schema: target.SchemaID, etag: target.ETag}
	process := func(ctx context.Context) error {
		if len(raw) != 0 {
			var chunks [][]c.TransactionOperation
			if err := json.Unmarshal(raw, &chunks); err != nil {
				return err
			}
			if index < 0 || index >= len(chunks) {
				return errors.New("invalid CSV chunk index")
			}
			chunk.rows = chunks[index]
			chunk.hash = digest(chunk.rows)
			// Persist intent before writing. Cancellation can now discard the
			// upload while retaining enough information to reconcile a commit.
			_, err := h.cfg.Engine.DB().ExecContext(ctx, "UPDATE af_data_csv_imports SET mapped_pending=?"+csvStepMatch+" AND mapped_pending='' AND status='queued' AND expires_at>UTC_TIMESTAMP(6)", append([]any{chunk.hash}, args...)...)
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
		_, retryErr := h.cfg.Engine.DB().ExecContext(retryCtx, "UPDATE af_data_csv_imports SET retry_at=UTC_TIMESTAMP(6)+INTERVAL 10 SECOND"+csvStepMatch+" AND status IN ('queued','pausing','canceling','expiring')", args...)
		return errors.Join(err, retryErr)
	}
	return nil
}

func (h *handler) advanceMappedCSV(ctx context.Context, tx *sql.Tx, p c.Principal, chunk mappedCSVChunk, index int, args []any) error {
	var status, fingerprint, pending string
	var total int
	var expired bool
	var primarySchema, primaryETag string
	err := tx.QueryRowContext(ctx, "SELECT status,schema_id,schema_etag,fingerprint,mapped_pending,total_chunks,expires_at<=UTC_TIMESTAMP(6) FROM af_data_csv_imports"+csvStepMatch+" FOR UPDATE", args...).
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
	if committed || status != "queued" || expired {
		next, nextStatus := index, "queued"
		if committed {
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
		keepInput := nextStatus == "queued" || nextStatus == "paused"
		_, err = tx.ExecContext(ctx, `UPDATE af_data_csv_imports SET
 mapped_target=IF(?,IF(?,`+csvClearCurrentLinksSQL+`,mapped_target),`+csvClearAllLinksSQL+`),
 next_chunk=?,status=?,mapped_pending='',
 chunk_data=IF(?,chunk_data,NULL),fingerprint=IF(?,fingerprint,''),retry_at=UTC_TIMESTAMP(6)`+csvStepMatch, append([]any{keepInput, committed, next, nextStatus, keepInput, keepInput}, args...)...)
		return err
	}
	if pending != chunk.hash || len(chunk.rows) == 0 {
		return errors.New("invalid mapped CSV intent")
	}
	guard := func() error { return h.checkCSVImportSession(ctx, p, fingerprint) }
	staged := false
	progress := func() error {
		res, err := tx.ExecContext(ctx, `UPDATE af_data_csv_imports SET status=IF(next_chunk+1=total_chunks,'succeeded','queued'),
 mapped_target=IF(next_chunk+1=total_chunks,`+csvClearAllLinksSQL+`,`+csvClearCurrentLinksSQL+`),
 chunk_data=IF(next_chunk+1=total_chunks,NULL,chunk_data),fingerprint=IF(next_chunk+1=total_chunks,'',fingerprint),
 next_chunk=next_chunk+1,mapped_pending='',retry_at=UTC_TIMESTAMP(6)`+csvStepMatch+" AND status='queued' AND expires_at>UTC_TIMESTAMP(6) AND mapped_pending=?", append(args, pending)...)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err == nil && count != 1 {
			return errors.New("mapped CSV step no longer current")
		}
		staged = err == nil
		return err
	}
	err = guard()
	if err == nil {
		err = h.writeMappedCSVChunk(ctx, tx, p, chunk, guard, progress)
	}
	// A source COMMIT error after staging platform progress is uncertain.
	var api *apiError
	if err == nil || staged || (errors.As(err, &api) && api.status == 429) {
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
	_, err = tx.ExecContext(ctx, "UPDATE af_data_csv_imports SET status='failed',mapped_pending='',error_json=?"+csvStepMatch, append([]any{detail}, args...)...)
	return err
}

func (h *handler) writeMappedCSVChunk(ctx context.Context, platformTx *sql.Tx, p c.Principal, chunk mappedCSVChunk, guard, progress func() error) error {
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
