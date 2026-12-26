package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) rebuildPostgresSearchIndex(ctx context.Context, p c.Principal, current c.CurrentDefinition, decision c.Decision) error {
	d := current.Definition
	spec, err := postgresManagedTable(d)
	if err != nil {
		return err
	}
	err = h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '15s'"); err != nil {
			return err
		}
		if err := pgLockPublication(ctx, tx, spec.name); err != nil {
			return err
		}
		// Keep the ready gate locked until the indexes and audit commit together.
		// A failed transaction leaves no persistent reindexing state to recover.
		const gate = `SELECT status,digest,storage_signature,definition FROM af_data_gates
			WHERE tenant_id=$1 AND definition_id=$2 FOR UPDATE`
		var status, etag, signature, raw string
		err := tx.QueryRowContext(ctx, gate, p.TenantID, d.ID).Scan(&status, &etag, &signature, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return problem(409, "mapping_unavailable", "模型存储尚未就绪")
		}
		if err != nil {
			return err
		}
		if err := rejectPlatformFamilyReservation(ctx, tx, p.TenantID, d.ID, true); err != nil {
			return err
		}
		var stored c.Definition
		if status != "ready" || etag != current.ETag || signature != storageSignature(d) ||
			json.Unmarshal([]byte(raw), &stored) != nil || digest(stored) != etag {
			return problem(409, "mapping_unavailable", "模型存储状态不允许重建")
		}
		if err := verifyPostgresManagedTable(ctx, tx, spec); err != nil {
			return err
		}
		for _, index := range spec.indexes {
			if !index.fulltext {
				continue
			}
			if _, err := tx.ExecContext(ctx, "REINDEX INDEX public."+pgManagedIdent(index.name)); err != nil {
				return err
			}
		}
		if err := verifyPostgresManagedTable(ctx, tx, spec); err != nil {
			return err
		}
		if err := h.recheckSearchRebuild(ctx, p, current, decision); err != nil {
			return err
		}
		return h.emitSearchRebuilt(ctx, tx, p, d.ID)
	})
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var api *apiError
	if errors.As(err, &api) {
		return err
	}
	return problem(503, "search_rebuild_incomplete", "全文索引重建未完成，请核对状态后重试")
}
