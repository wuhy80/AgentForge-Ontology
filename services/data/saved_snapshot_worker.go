package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// RunSavedSnapshotWorker resumes due subscriptions from the platform store.
func RunSavedSnapshotWorker(ctx context.Context, cfg Config) {
	if cfg.Engine == nil || cfg.SessionChecker == nil {
		return
	}
	h := &handler{cfg: cfg, client: cfg.HTTPClient}
	if h.client == nil {
		h.client = &http.Client{Timeout: 10 * time.Second}
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := h.refreshSnapshotBatch(ctx, cfg.ImportAndSnapshotTenantID); err != nil && ctx.Err() == nil {
				log.Printf("saved query subscription refresh failed: %T", err)
			}
		}
	}
}

func queueTenantFilter(tenant string) (string, []any) {
	if tenant == "" {
		return "", nil
	}
	return " AND tenant_id=?", []any{tenant}
}

// A nonempty tenant scopes both cleanup and claiming to the same queue.
func (h *handler) refreshSnapshotBatch(ctx context.Context, tenant string) error {
	scope, args := queueTenantFilter(tenant)
	now := h.platformNow()
	expired := "expires_at<=" + now + scope + " ORDER BY expires_at LIMIT 32"
	// MySQL can wait on a locked row even before the claim if a plain
	// DELETE scans it. Materialize at most 32 unlocked keys first (LIMIT
	// prevents merging) and drive the delete by primary key in that order.
	purge := `DELETE s FROM (
		SELECT tenant_id,user_id,template_id FROM af_data_saved_query_snapshots
		WHERE ` + expired + ` FOR UPDATE SKIP LOCKED
	) AS e STRAIGHT_JOIN af_data_saved_query_snapshots AS s
	ON s.tenant_id=e.tenant_id AND s.user_id=e.user_id AND s.template_id=e.template_id`
	if h.cfg.Engine.Capabilities().Driver == "postgresql" {
		purge = `WITH expired AS (
			SELECT tenant_id,user_id,template_id FROM af_data_saved_query_snapshots
			WHERE ` + expired + ` FOR UPDATE SKIP LOCKED
		)
		DELETE FROM af_data_saved_query_snapshots s USING expired e
		WHERE s.tenant_id=e.tenant_id AND s.user_id=e.user_id AND s.template_id=e.template_id`
	}
	if _, err := h.cfg.Engine.DB().ExecContext(ctx, h.platformBind(purge), args...); err != nil {
		return err
	}
	var job snapshotJob
	var params []byte
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		claim := `SELECT tenant_id,user_id,template_id,template_etag,config_id,fingerprint,params
			FROM af_data_saved_query_snapshots WHERE due_at<=` + now + " AND expires_at>" + now + scope +
			" ORDER BY due_at,tenant_id,user_id,template_id LIMIT 1 FOR UPDATE SKIP LOCKED"
		err := tx.QueryRowContext(ctx, h.platformBind(claim), args...).Scan(&job.p.TenantID, &job.p.Subject, &job.templateID, &job.templateETag, &job.info.ID, &job.fingerprint, &params)
		if err != nil {
			return err
		}
		job.lease = c.NewID()
		lease := "UPDATE af_data_saved_query_snapshots SET lease_id=?,due_at=" + h.snapshotDue("1") + " WHERE " + snapshotKey
		_, err = tx.ExecContext(ctx, h.platformBind(lease), job.lease, job.p.TenantID, job.p.Subject, job.templateID)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Decode after claiming. Rolling back on a malformed parameter set
	// would leave the same subscription at the head of every batch.
	if err := json.Unmarshal(params, &job.params); err != nil {
		return h.finishSnapshotRefresh(ctx, job, nil, err)
	}
	run, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	payload, _, failure := h.captureSnapshot(run, job)
	return h.finishSnapshotRefresh(ctx, job, payload, failure)
}

// minutes is a fixed SQL expression. Use the same statement clock for the
// check time and the next due time, even after waiting for a row lock.
func (h *handler) snapshotDue(minutes string) string {
	if h.cfg.Engine.Capabilities().Driver == "postgresql" {
		return h.platformNow() + " + (" + minutes + ") * INTERVAL '1 minute'"
	}
	return "TIMESTAMPADD(MINUTE," + minutes + "," + h.platformNow() + ")"
}

func (h *handler) finishSnapshotRefresh(ctx context.Context, job snapshotJob, payload []byte, failure error) error {
	// Unsubscribing, replacing the snapshot or reclaiming the lease fences
	// out stale completions, including failures and revocations.
	owned := h.snapshotLive() + " AND config_id=? AND lease_id=?"
	key := []any{job.p.TenantID, job.p.Subject, job.templateID, job.info.ID, job.lease}
	if failure != nil {
		var access *apiError
		db := h.cfg.Engine.DB()
		if errors.As(failure, &access) && (access.status == 401 || access.status == 403 || access.status == 404) {
			_, err := db.ExecContext(ctx, h.platformBind("DELETE FROM af_data_saved_query_snapshots WHERE "+owned), key...)
			return err
		}
		retry := "UPDATE af_data_saved_query_snapshots SET failed=TRUE,payload='',lease_id=NULL,checked_at=" +
			h.platformNow() + ",due_at=" + h.snapshotDue("GREATEST(interval_minutes,5)") + " WHERE " + owned
		_, err := db.ExecContext(ctx, h.platformBind(retry), key...)
		return err
	}
	return h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		var previous []byte
		if err := tx.QueryRowContext(ctx, h.platformBind("SELECT payload FROM af_data_saved_query_snapshots WHERE "+owned+" FOR UPDATE"), key...).Scan(&previous); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		changed := 0
		if !sameSnapshotContent(previous, payload) {
			changed = 1
		}
		update := "UPDATE af_data_saved_query_snapshots SET result_revision=result_revision+?,payload=?,failed=FALSE,checked_at=" +
			h.platformNow() + ",due_at=" + h.snapshotDue("interval_minutes") + ",lease_id=NULL WHERE " + owned
		_, err := tx.ExecContext(ctx, h.platformBind(update), append([]any{changed, payload}, key...)...)
		return err
	})
}
