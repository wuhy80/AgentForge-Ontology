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
			if err := h.refreshDueSnapshot(ctx); err != nil && ctx.Err() == nil {
				log.Printf("saved query subscription refresh failed: %T", err)
			}
		}
	}
}

func (h *handler) refreshDueSnapshot(ctx context.Context) error {
	db := h.cfg.Engine.DB()
	if _, err := db.ExecContext(ctx, "DELETE FROM af_data_saved_query_snapshots WHERE expires_at<=UTC_TIMESTAMP(6) ORDER BY expires_at LIMIT 32"); err != nil {
		return err
	}
	var job snapshotJob
	err := h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		var params []byte
		err := tx.QueryRowContext(ctx, `SELECT tenant_id,user_id,template_id,template_etag,config_id,fingerprint,params
 FROM af_data_saved_query_snapshots WHERE due_at<=UTC_TIMESTAMP(6) AND expires_at>UTC_TIMESTAMP(6)
 ORDER BY due_at,tenant_id,user_id,template_id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&job.p.TenantID, &job.p.Subject, &job.templateID, &job.templateETag, &job.info.ID, &job.fingerprint, &params)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(params, &job.params); err != nil {
			return err
		}
		job.lease = c.NewID()
		_, err = tx.ExecContext(ctx, "UPDATE af_data_saved_query_snapshots SET lease_id=?, due_at=UTC_TIMESTAMP(6)+INTERVAL 1 MINUTE WHERE "+snapshotKey, job.lease, job.p.TenantID, job.p.Subject, job.templateID)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	run, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	payload, _, failure := h.captureSnapshot(run, job)
	// An expired lease, unsubscribe, or replacement excludes this worker from
	// updating the row. No business data is delivered by the background worker.
	const owned = snapshotLive + " AND config_id=? AND lease_id=?"
	key := []any{job.p.TenantID, job.p.Subject, job.templateID, job.info.ID, job.lease}
	if failure != nil {
		var access *apiError
		if errors.As(failure, &access) && (access.status == 401 || access.status == 403 || access.status == 404) {
			_, err = db.ExecContext(ctx, "DELETE FROM af_data_saved_query_snapshots WHERE "+owned, key...)
		} else {
			_, err = db.ExecContext(ctx, `UPDATE af_data_saved_query_snapshots SET failed=TRUE,payload='',lease_id=NULL,
 checked_at=UTC_TIMESTAMP(6),due_at=TIMESTAMPADD(MINUTE,GREATEST(interval_minutes,5),UTC_TIMESTAMP(6)) WHERE `+owned, key...)
		}
		return err
	}
	return h.cfg.Engine.WithTx(ctx, func(tx *sql.Tx) error {
		var previous []byte
		if err := tx.QueryRowContext(ctx, "SELECT payload FROM af_data_saved_query_snapshots WHERE "+owned+" FOR UPDATE", key...).Scan(&previous); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		changed := 0
		if !sameSnapshotContent(previous, payload) {
			changed = 1
		}
		_, err := tx.ExecContext(ctx, `UPDATE af_data_saved_query_snapshots
 SET result_revision=result_revision+?,payload=?,failed=FALSE,
 checked_at=UTC_TIMESTAMP(6),due_at=TIMESTAMPADD(MINUTE,interval_minutes,UTC_TIMESTAMP(6)),lease_id=NULL WHERE `+owned, append([]any{changed, payload}, key...)...)
		return err
	})
}
