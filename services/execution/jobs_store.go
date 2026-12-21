package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type jobStore interface {
	admitJob(context.Context, Record) (bool, error)
	leaseJob(context.Context) (Record, error)
	leaseCommittingJob(context.Context) (Record, error)
	hasReadyJob(context.Context) (bool, error)
	jobActive(context.Context, Record) (bool, error)
	finishJob(context.Context, Record) (bool, error)
	cancelJob(context.Context, string, string, string) (Record, error)
	purgeJobs(context.Context) error
	interruptExpiredInvocations(context.Context) error
	listJobs(context.Context, string, string, string, string, int) ([]c.InvocationSummary, error)
}

const retainedJob = "(job_purge_at IS NULL OR job_purge_at>UTC_TIMESTAMP(6))"

func (s *SQLStore) hasReadyJob(ctx context.Context) (bool, error) {
	var ready bool
	err := s.DB.QueryRowContext(ctx, s.bind(`SELECT EXISTS(SELECT 1 FROM af_execution_invocations
		WHERE (status IN ('queued','job_running') OR (status='committing' AND job_created IS NOT NULL))
		AND deadline_at<=UTC_TIMESTAMP(6))`)).Scan(&ready)
	return ready, err
}

func (s *SQLStore) retryPredicate() string {
	return s.pick("COALESCE(JSON_EXTRACT(record_json,'$.job.lifecycle.retry'),0)=?",
		"COALESCE((record_json::json #>> '{job,lifecycle,retry}')::bigint,0)=?")
}

func (s *SQLStore) jobActive(ctx context.Context, record Record) (bool, error) {
	var active bool
	err := s.DB.QueryRowContext(ctx, s.bind(`SELECT EXISTS(SELECT 1 FROM af_execution_invocations
		WHERE tenant_id=? AND id=? AND status='job_running' AND job_attempt=? AND deadline_at>UTC_TIMESTAMP(6)
		AND `+s.retryPredicate()+`)`),
		record.TenantID, record.Invocation.ID, record.Invocation.Attempt, lifecycleJobGeneration(record)).Scan(&active)
	return active, err
}

func (s *SQLStore) CheckJobs(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, "SELECT job_attempt,job_created,job_purge_at,draft_deadline,pending_target,pending_implementation,request_identity,stopped,last_due_at,last_outcome,last_job_id,retry_at,ready_at FROM af_execution_invocations, af_execution_job_admissions, af_execution_schedules LIMIT 0")
	if err != nil {
		return err
	}
	return rows.Close()
}

func (s *SQLStore) admitJob(ctx context.Context, record Record) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	claimed, err := s.admitJobTx(ctx, tx, record)
	if err != nil {
		return false, err
	}
	return claimed, tx.Commit()
}

func (s *SQLStore) admitJobTx(ctx context.Context, tx *sql.Tx, record Record) (bool, error) {
	if err := s.lockAdmission(ctx, tx, record.TenantID); err != nil {
		return false, err
	}
	var pending int
	var duplicate bool
	if err := tx.QueryRowContext(ctx, s.bind(`SELECT EXISTS(SELECT 1 FROM af_execution_invocations
		WHERE tenant_id=? AND subject_id=? AND request_key=? AND `+retainedJob+`)`), record.TenantID, record.SubjectID, record.RequestKey).Scan(&duplicate); err != nil {
		return false, err
	}
	if duplicate {
		return false, nil
	}
	if err := tx.QueryRowContext(ctx, s.bind(`SELECT COUNT(*) FROM af_execution_invocations
		WHERE tenant_id=? AND (status IN ('queued','job_running') OR (status='committing' AND job_created IS NOT NULL))`), record.TenantID).Scan(&pending); err != nil {
		return false, err
	}
	if pending >= 32 {
		return false, problem(429, "job_queue_full", "当前租户待处理任务已满，请稍后重试")
	}
	return s.claimRecord(ctx, tx, record)
}

func awaitingFirstClaim(record Record) bool {
	return record.Invocation.Attempt == 0 && record.Invocation.FirstClaimedAt == "" &&
		(lifecycleJobGeneration(record) == 0 || record.Job.Lifecycle.NeverPreviouslyClaimed)
}

func (s *SQLStore) leaseJob(ctx context.Context) (Record, error) {
	return s.leaseReadyJob(ctx, false)
}

func (s *SQLStore) leaseCommittingJob(ctx context.Context) (Record, error) {
	return s.leaseReadyJob(ctx, true)
}

func (s *SQLStore) leaseReadyJob(ctx context.Context, committingOnly bool) (Record, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	source := "SELECT record_json FROM af_execution_invocations" + s.pick(" FORCE INDEX (job_claim)", "")
	claim := source + `
		WHERE status=? AND deadline_at<=UTC_TIMESTAMP(6)
		ORDER BY deadline_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`
	record, err := scanRecord(tx.QueryRowContext(ctx, s.bind(source+`
		WHERE status='committing' AND job_created IS NOT NULL AND deadline_at<=UTC_TIMESTAMP(6)
		ORDER BY deadline_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`)))
	if err == nil {
		_, err = tx.ExecContext(ctx, s.bind(`UPDATE af_execution_invocations SET deadline_at=UTC_TIMESTAMP(6)+INTERVAL 30 SECOND
			WHERE tenant_id=? AND id=?`), record.TenantID, record.Invocation.ID)
		if err != nil {
			return Record{}, err
		}
		return record, tx.Commit()
	}
	if committingOnly || !errors.Is(err, sql.ErrNoRows) {
		return Record{}, err
	}
	record, err = scanRecord(tx.QueryRowContext(ctx, s.bind(claim), "job_running"))
	if errors.Is(err, sql.ErrNoRows) {
		record, err = scanRecord(tx.QueryRowContext(ctx, s.bind(claim), "queued"))
	}
	if err != nil {
		return Record{}, err
	}
	record.Invocation.Status = "running"
	if awaitingFirstClaim(record) {
		record.Invocation.FirstClaimedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	record.Invocation.Attempt++
	record.Invocation.Error = nil
	raw, err := json.Marshal(record)
	if err != nil {
		return Record{}, err
	}
	_, err = tx.ExecContext(ctx, s.bind(`UPDATE af_execution_invocations SET status='job_running',
		job_attempt=?,deadline_at=UTC_TIMESTAMP(6)+INTERVAL 60 SECOND,record_json=?
		WHERE tenant_id=? AND id=?`), record.Invocation.Attempt, string(raw), record.TenantID, record.Invocation.ID)
	if err != nil {
		return Record{}, err
	}
	return record, tx.Commit()
}

func (s *SQLStore) finishJob(ctx context.Context, record Record) (bool, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	var delay int
	if record.Invocation.Status == "queued" {
		delay = 5 * record.Invocation.Attempt
	}
	result, err := s.DB.ExecContext(ctx, s.bind(`UPDATE af_execution_invocations SET status=?,record_json=?,
		deadline_at=UTC_TIMESTAMP(6)+`+s.pick("INTERVAL ? SECOND", "(?::integer * INTERVAL '1 second')")+`,
        job_purge_at=CASE WHEN ?='queued' THEN NULL ELSE UTC_TIMESTAMP(6)+INTERVAL 30 DAY END
		WHERE tenant_id=? AND id=? AND status='job_running' AND job_attempt=? AND deadline_at>UTC_TIMESTAMP(6)
		AND `+s.retryPredicate()),
		record.Invocation.Status, string(raw), delay, record.Invocation.Status, record.TenantID, record.Invocation.ID, record.Invocation.Attempt, lifecycleJobGeneration(record))
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *SQLStore) cancelJob(ctx context.Context, tenant, subject, id string) (Record, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	record, err := scanRecord(tx.QueryRowContext(ctx, s.bind(`SELECT record_json FROM af_execution_invocations
		WHERE tenant_id=? AND subject_id=? AND id=? AND `+retainedJob+` FOR UPDATE`), tenant, subject, id))
	if err != nil {
		return Record{}, err
	}
	if record.Job == nil {
		return Record{}, sql.ErrNoRows
	}
	switch record.Invocation.Status {
	case "queued", "running":
		closeJob(&record, "canceled", "", "")
		raw, err := json.Marshal(record)
		if err != nil {
			return Record{}, err
		}
		if _, err := tx.ExecContext(ctx, s.bind("UPDATE af_execution_invocations SET status='canceled',record_json=?,job_purge_at=UTC_TIMESTAMP(6)+INTERVAL 30 DAY WHERE tenant_id=? AND id=?"), string(raw), tenant, id); err != nil {
			return Record{}, err
		}
	case "canceled":
	case "committing":
		return Record{}, problem(409, "transaction_pending", "写计划已经进入提交阶段，不能取消")
	default:
		return Record{}, problem(409, "job_finished", "任务已结束")
	}
	return record, tx.Commit()
}

func (s *SQLStore) purgeJobs(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, s.bind(s.pick("DELETE FROM af_execution_invocations WHERE job_purge_at<=UTC_TIMESTAMP(6) ORDER BY job_purge_at LIMIT 200",
		`WITH expired AS (SELECT tenant_id,id FROM af_execution_invocations
            WHERE job_purge_at<=UTC_TIMESTAMP(6) ORDER BY job_purge_at LIMIT 200 FOR UPDATE SKIP LOCKED)
        DELETE FROM af_execution_invocations i USING expired e WHERE i.tenant_id=e.tenant_id AND i.id=e.id`)))
	return err
}

// A synchronous claim may outlive its API process. Both Prepare and Finish
// compare the same status, so a committed plan can never be interrupted here.
func (s *SQLStore) interruptExpiredInvocations(ctx context.Context) error {
	if s.postgres {
		return s.interruptPostgres(ctx)
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE af_execution_invocations FORCE INDEX (job_claim)
		SET status='interrupted',record_json=JSON_SET(JSON_REMOVE(record_json,'$.invocation.output'),
			'$.invocation.status','interrupted','$.invocation.finishedAt',?,
			'$.invocation.error',JSON_OBJECT('code','execution_interrupted','message',?))
		WHERE status='running' AND deadline_at<=UTC_TIMESTAMP(6) AND job_created IS NULL
		  AND JSON_EXTRACT(record_json,'$.transaction') IS NULL
		  AND (draft_deadline IS NOT NULL OR COALESCE(JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.mode')),'') IN ('','current'))
		ORDER BY deadline_at,id LIMIT 32`,
		time.Now().UTC().Format(time.RFC3339Nano), interruptedMessage)
	return err
}

func (s *SQLStore) listJobs(ctx context.Context, tenant, subject, created, id string, limit int) ([]c.InvocationSummary, error) {
	rows, err := s.DB.QueryContext(ctx, s.bind(`SELECT id,job_created,job_attempt,`+s.pick(`
		JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.definitionName')),
		JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.kind')),
		IF(status='job_running','running',status),
		COALESCE(JSON_UNQUOTE(JSON_EXTRACT(record_json,'$.invocation.finishedAt')),'')`,
		`record_json::json #>> '{invocation,definitionName}',
        record_json::json #>> '{invocation,kind}',
        CASE WHEN status='job_running' THEN 'running' ELSE status END,
        COALESCE(record_json::json #>> '{invocation,finishedAt}','')`)+`
		FROM af_execution_invocations
		WHERE tenant_id=? AND subject_id=? AND job_created IS NOT NULL
		AND `+retainedJob+`
		AND (job_created<? OR (job_created=? AND id<?)) ORDER BY job_created DESC,id DESC LIMIT ?`),
		tenant, subject, created, created, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]c.InvocationSummary, 0, limit)
	for rows.Next() {
		var item c.InvocationSummary
		if err := rows.Scan(&item.ID, &item.CreatedAt, &item.Attempt, &item.DefinitionName, &item.Kind, &item.Status, &item.FinishedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (h *handler) reapJobs(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		expiryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := h.jobs.interruptExpiredInvocations(expiryCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("execution invocation expiry failed: %T", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			purgeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := h.jobs.purgeJobs(purgeCtx)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("execution job retention failed: %T", err)
			}
		}
	}
}
