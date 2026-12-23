package data

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

const invalidLifecycleEvent = "invalid_lifecycle_event"

func computeFingerprint(r *http.Request) string {
	check, err := platform.SessionRequest(r)
	if err != nil {
		return ""
	}
	return sessionFingerprint(check.Token)
}

func sessionFingerprint(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

type mutationFingerprintKey struct{}

func mutationContext(r *http.Request) context.Context {
	return context.WithValue(r.Context(), mutationFingerprintKey{}, computeFingerprint(r))
}

// The interval is bound in seconds. Use the platform clock for both
// scheduling and admission, regardless of the execution service's clock.
func lifecycleDueSQL(postgres bool) string {
	if postgres {
		return "statement_timestamp() + ? * interval '1 second'"
	}
	return "UTC_TIMESTAMP(6) + INTERVAL ? SECOND"
}

func saveManagedLifecycleCompute(ctx context.Context, tx *sql.Tx, fingerprint, id string, postgres bool) error {
	status, code := "pending", ""
	if fingerprint == "" {
		status, code = "failed", "browser_session_required"
	}
	stmt := `INSERT INTO af_data_lifecycle_computations
		(id,fingerprint,expires_at,status,failure_code) VALUES (?,?,` + lifecycleDueSQL(postgres) + `,?,?)`
	_, err := tx.ExecContext(ctx, managedSQL(stmt, postgres), id, fingerprint, 15*60, status, code)
	return err
}

func (h *handler) deliverLifecycleComputations(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		err := h.deliverLifecycleComputation(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			log.Printf("lifecycle computation delivery failed: %T", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *handler) deliverLifecycleComputation(ctx context.Context) error {
	db := h.cfg.Engine.DB()
	attemptCtx, stopAttempt := context.WithTimeout(ctx, 10*time.Second)
	defer stopAttempt()
	var delivery c.LifecycleComputeDelivery
	var id, tenant, eventType, payload, invocationID string
	var revision int
	postgres := h.platformPostgres()
	due := lifecycleDueSQL(postgres)
	lookup := `SELECT q.id,o.tenant_id,o.schema_id,o.event_type,o.payload,q.fingerprint,q.expires_at,q.revision,q.invocation_id,q.retry_generation
		FROM af_data_lifecycle_computations q JOIN af_data_outbox o ON o.id=q.id
		WHERE q.status IN ('pending','queued','running') AND q.retry_at<=` + managedNow(postgres) + `
		ORDER BY q.retry_at,q.id LIMIT 1`
	err := db.QueryRowContext(attemptCtx, lookup).Scan(&id, &tenant, &delivery.SchemaID, &eventType, &payload, &delivery.SessionFingerprint,
		&delivery.ExpiresAt, &revision, &invocationID, &delivery.Retry)
	if err != nil {
		return err
	}
	var result c.LifecycleComputeStatus
	if json.Unmarshal([]byte(payload), &delivery.Event) != nil || delivery.Event.RunID != id || !matchesLifecycleEventType(eventType, delivery.Event.EventType) {
		// The stored event is immutable. Re-reading it would starve the
		// shared queue or send a different run under this delivery's identity.
		result = c.LifecycleComputeStatus{Status: "failed", FailureCode: invalidLifecycleEvent}
	} else {
		result, err = h.sendLifecycleComputation(attemptCtx, tenant, delivery)
	}
	stopAttempt()
	// Even when Execution consumes the entire attempt deadline, persist
	// the outcome with a fresh DB deadline that still honors worker shutdown.
	updateCtx, stopUpdate := context.WithTimeout(ctx, 3*time.Second)
	defer stopUpdate()
	if err != nil {
		if time.Now().After(delivery.ExpiresAt.Add(time.Hour)) {
			result = c.LifecycleComputeStatus{Status: "failed", FailureCode: "delivery_expired"}
		} else {
			backoff := "UPDATE af_data_lifecycle_computations SET retry_at=" + due + " WHERE id=? AND revision=?"
			_, updateErr := db.ExecContext(updateCtx, h.platformBind(backoff), 5, id, revision)
			return updateErr
		}
	}
	if result.InvocationID == "" {
		result.InvocationID = invocationID
	}
	update := `UPDATE af_data_lifecycle_computations SET status=?,invocation_id=?,failure_code=?,
		fingerprint=CASE WHEN ?='succeeded' THEN '' ELSE fingerprint END,
		retry_at=` + due + `,revision=revision+1 WHERE id=? AND revision=?`
	_, err = db.ExecContext(updateCtx, h.platformBind(update),
		result.Status, result.InvocationID, result.FailureCode, result.Status, 3, id, revision)
	return err
}

func (h *handler) sendLifecycleComputation(ctx context.Context, tenant string, delivery c.LifecycleComputeDelivery) (c.LifecycleComputeStatus, error) {
	var result c.LifecycleComputeStatus
	body, err := json.Marshal(delivery)
	if err != nil {
		return result, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.cfg.ExecutionURL, "/")+"/internal/lifecycle-computations", bytes.NewReader(body))
	if err != nil {
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.ServiceToken)
	req.Header.Set("X-Tenant-ID", tenant)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	const maxReceiptBytes = 4096
	receipt, err := io.ReadAll(io.LimitReader(resp.Body, maxReceiptBytes+1))
	if err != nil || len(receipt) > maxReceiptBytes {
		return result, errors.New("lifecycle computation response unavailable")
	}
	switch resp.StatusCode {
	case http.StatusOK:
		if err := json.Unmarshal(receipt, &result); err != nil {
			return c.LifecycleComputeStatus{}, err
		}
		switch result.Status {
		case "queued", "running", "succeeded", "failed", "timed_out", "canceled", "interrupted":
			if result.InvocationID == delivery.Event.RunID && len(result.FailureCode) <= 64 && !strings.ContainsRune(result.FailureCode, 0) {
				return result, nil
			}
		}
	case 401, 403, 404, 409, 422:
		var failure c.Error
		if json.Unmarshal(receipt, &failure) == nil && failure.Code != "" && failure.Code != "unauthorized" && len(failure.Code) <= 64 && !strings.ContainsRune(failure.Code, 0) {
			return c.LifecycleComputeStatus{Status: "failed", FailureCode: failure.Code}, nil
		}
	}
	return c.LifecycleComputeStatus{}, errors.New("lifecycle computation response unavailable")
}

const lifecycleRetryWindowSeconds = 29 * 24 * 60 * 60

const lifecycleRetryRunJoin = ` JOIN af_data_record_lifecycle_runs r ON r.id=o.id
	AND r.tenant_id=o.tenant_id AND r.schema_id=o.schema_id AND r.entity_id=o.entity_id`

func lifecycleComputeRetrySQL(postgres bool) string {
	// Only an acknowledged invocation advances the retry generation. Both
	// platforms claim the failed run and refresh its deadline in one update.
	const target = "UPDATE af_data_lifecycle_computations q"
	set := ` SET status='pending',failure_code='',fingerprint=CASE WHEN r.actor=? THEN ? ELSE q.fingerprint END,
		expires_at=` + lifecycleDueSQL(postgres) + `,retry_at=` + managedNow(postgres) + `,revision=q.revision+1,
		retry_generation=q.retry_generation+CASE WHEN q.invocation_id='' THEN 0 ELSE 1 END`
	stmt := target + " JOIN af_data_outbox o ON q.id=o.id" + lifecycleRetryRunJoin + set + " WHERE "
	if postgres {
		stmt = target + set + " FROM af_data_outbox o" + lifecycleRetryRunJoin + " WHERE q.id=o.id AND "
	}
	return stmt + `q.id=? AND o.tenant_id=? AND o.schema_id=? AND o.entity_id=?
		AND q.status IN ('failed','timed_out','canceled','interrupted') AND o.created_at>` + lifecycleDueSQL(postgres) + `
		AND q.failure_code<>? AND (r.actor=? OR (? AND q.fingerprint<>'' AND r.event_type NOT IN (?,?)))`
}

func (h *handler) retryLifecycleCompute(w http.ResponseWriter, r *http.Request) {
	p, err := h.principal(r)
	if err != nil {
		writeError(w, err)
		return
	}
	schema, record, run := r.PathValue("schemaId"), r.PathValue("entityId"), r.PathValue("runId")
	if !uuidPattern.MatchString(schema) || !uuidPattern.MatchString(record) || !uuidPattern.MatchString(run) {
		writeError(w, problem(404, "not_found", "流转记录不可访问"))
		return
	}
	fingerprint := computeFingerprint(r)
	if fingerprint == "" {
		writeError(w, problem(403, "browser_session_required", "请使用工作台会话重试阶段计算"))
		return
	}
	user, _ := platform.SessionUser(r)
	administrator := user.Administrator && user.TenantID == p.TenantID && user.ID == p.Subject
	err = h.withLifecycleTarget(r.Context(), p, schema, record, true, func(tx *sql.Tx, _ c.Decision, _ c.Definition, _ *c.SchemaLifecycle) error {
		var linkEvent []byte
		const lookup = "SELECT o.payload FROM af_data_outbox o" + lifecycleRetryRunJoin + `
			WHERE o.tenant_id=? AND o.schema_id=? AND o.entity_id=? AND o.id=? AND r.actor=? AND r.event_type IN (?,?)`
		err := tx.QueryRowContext(r.Context(), h.platformBind(lookup), p.TenantID, schema, record, run, p.Subject,
			c.LifecycleLinkCreated, c.LifecycleLinkDeleted).Scan(&linkEvent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			var event c.RecordTransitionEvent
			if json.Unmarshal(linkEvent, &event) != nil || !uuidPattern.MatchString(event.LinkID) {
				return problem(409, "compute_retry_unavailable", "无法核对原关系")
			}
			// The endpoint gate is already held, in the same order as edge writes.
			// Hold the Link gate until the requeued delivery is durable.
			var status string
			const gate = "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=? FOR UPDATE"
			err = tx.QueryRowContext(r.Context(), h.platformBind(gate), p.TenantID, event.LinkID).Scan(&status)
			if errors.Is(err, sql.ErrNoRows) || err == nil && status != "ready" {
				return problem(409, "compute_retry_unavailable", "触发计算的关系当前不可用")
			}
			if err != nil {
				return err
			}
		}
		stmt := lifecycleComputeRetrySQL(h.platformPostgres())
		result, err := tx.ExecContext(r.Context(), h.platformBind(stmt),
			p.Subject, fingerprint, 15*60, run, p.TenantID, schema, record, -lifecycleRetryWindowSeconds,
			invalidLifecycleEvent, p.Subject, administrator, c.LifecycleLinkCreated, c.LifecycleLinkDeleted)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n == 0 {
			return problem(409, "compute_retry_unavailable", "此阶段计算暂不可重试")
		}
		return err
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
