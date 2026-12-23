package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func (h *handler) notifyLifecycleRecipients(ctx context.Context, tx *sql.Tx, actor c.Principal, d c.Definition, record, run, stageID string) error {
	const limit = 200
	// Bound the batch independently of the parent transaction so a slow
	// authorization service leaves time to record the failed delivery.
	deliveryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var accounts []string
	for _, stage := range d.Schema.Lifecycle.Stages {
		if stage.ID == stageID {
			accounts = stage.NotifyAccountIDs
			break
		}
	}
	if len(accounts) > c.MaxLifecycleStageRecipients {
		return problem(422, "lifecycle_notice_budget", "阶段通知账号超出检查预算")
	}
	accountJSON, err := json.Marshal(append([]string{}, accounts...))
	if err != nil {
		return err
	}
	// Match the binary subject identity of both stored sources before
	// excluding the actor and applying the distinct-recipient budget.
	configured := `SELECT CAST(account_id AS BINARY) FROM JSON_TABLE(?, '$[*]' COLUMNS(account_id VARCHAR(36) PATH '$')) AS configured`
	if h.platformPostgres() {
		configured = `SELECT jsonb_array_elements_text(?::jsonb) COLLATE "C"`
	}
	query := `SELECT subject_id FROM (
		SELECT subject_id FROM af_data_record_follows WHERE ` + lifecycleStageScope + `
		UNION DISTINCT
		SELECT assignee FROM af_data_record_approvals WHERE ` + lifecycleStageScope + ` AND state='pending'
		UNION DISTINCT
		` + configured + `
	) recipients WHERE subject_id<>? ORDER BY subject_id LIMIT ?`
	rows, err := tx.QueryContext(ctx, h.platformBind(query),
		actor.TenantID, d.ID, record, actor.TenantID, d.ID, record, string(accountJSON), actor.Subject, limit+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	var recipients []string
	for rows.Next() {
		var subject string
		if err := rows.Scan(&subject); err != nil {
			return err
		}
		recipients = append(recipients, subject)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(recipients) > limit {
		return problem(422, "lifecycle_notice_budget", "通知接收人数超出检查预算")
	}
	type delivery struct {
		recipient c.Principal
		read      c.Decision
	}
	deliveries := make([]delivery, 0, len(recipients))
	insert := h.platformBind(`INSERT INTO af_data_record_notices
		(tenant_id,subject_id,id,schema_id,entity_id,created_at,kind) VALUES (?,?,?,?,?,` + h.platformNow() + `,?)`)
	for _, subject := range recipients {
		recipient := c.Principal{TenantID: actor.TenantID, Subject: subject, ExpiresAt: time.Now().Add(time.Minute).Unix()}
		read, err := h.authorize(deliveryCtx, recipient, "instance.read", d.ID)
		if err == nil {
			_, err = selectManagedFields(ctx, tx, d, nil, actor.TenantID, record, read.RowFilter, false, h.platformPostgres())
		}
		if err != nil {
			var failure *apiError
			if errors.As(err, &failure) && (failure.status == 401 || failure.status == 403 || failure.status == 404) {
				continue
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, insert, actor.TenantID, subject, run, d.ID, record, lifecycleNoticeKind); err != nil {
			return err
		}
		deliveries = append(deliveries, delivery{recipient: recipient, read: read})
	}
	// Recheck after all inserts so an authorization change while processing
	// another recipient rolls back the entire delivery attempt.
	for _, notice := range deliveries {
		if err := h.recheck(deliveryCtx, notice.recipient, "instance.read", d.ID, notice.read); err != nil {
			return err
		}
	}
	return nil
}

// Return the delivery error separately so the caller can commit its failure status.
func (h *handler) attemptLifecycleNotice(ctx context.Context, tx *sql.Tx, p c.Principal, d c.Definition, recordID, runID, stageID string) (error, error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT lifecycle_notice"); err != nil {
		return nil, err
	}
	deliveryErr := h.notifyLifecycleRecipients(ctx, tx, p, d, recordID, runID, stageID)
	code := ""
	if deliveryErr != nil {
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT lifecycle_notice"); err != nil {
			return nil, err
		}
		code = "delivery_failed"
		var failure *apiError
		if errors.As(deliveryErr, &failure) {
			switch failure.code {
			case "authorization_unavailable", "authorization_changed", "lifecycle_notice_budget":
				code = failure.code
			}
		}
	}
	const update = "UPDATE af_data_record_lifecycle_runs SET notification_failed=?,notification_failure_code=? WHERE " + lifecycleStageScope + " AND id=?"
	_, err := tx.ExecContext(ctx, h.platformBind(update), deliveryErr != nil, code, p.TenantID, d.ID, recordID, runID)
	return deliveryErr, err
}

func (h *handler) retryLifecycleNotice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	schemaID, recordID, runID := r.PathValue("schemaId"), r.PathValue("entityId"), r.PathValue("runId")
	if !uuidPattern.MatchString(schemaID) || !uuidPattern.MatchString(recordID) || !uuidPattern.MatchString(runID) {
		writeError(w, problem(404, "not_found", "流转记录不可访问"))
		return
	}
	err = h.retryLifecycleDelivery(ctx, p, schemaID, recordID, runID)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) retryLifecycleDelivery(ctx context.Context, p c.Principal, schemaID, recordID, runID string) error {
	var deliveryErr error
	err := h.withLifecycleTarget(ctx, p, schemaID, recordID, true, func(tx *sql.Tx, _ c.Decision, d c.Definition, _ *c.SchemaLifecycle) error {
		var failed bool
		var stageID string
		const lookup = "SELECT notification_failed,to_stage_id FROM af_data_record_lifecycle_runs WHERE " + lifecycleStageScope + " AND id=? AND actor=? FOR UPDATE"
		err := tx.QueryRowContext(ctx, h.platformBind(lookup),
			p.TenantID, schemaID, recordID, runID, p.Subject).Scan(&failed, &stageID)
		if errors.Is(err, sql.ErrNoRows) {
			return problem(404, "not_found", "流转记录不可访问")
		}
		if err != nil || !failed {
			return err
		}
		deliveryErr, err = h.attemptLifecycleNotice(ctx, tx, p, d, recordID, runID, stageID)
		return err
	})
	if err != nil {
		return err
	}
	return deliveryErr
}
