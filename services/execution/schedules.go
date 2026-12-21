package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

type schedule struct {
	c.ScheduleRequest
	ID          string `json:"id"`
	Fingerprint string `json:"sessionFingerprint,omitempty"`
}

// JSON marshaling can expand a single input byte to a six-byte escape.
// Allow for the server-added ID and fingerprint in addition to request data.
const maxStoredScheduleBytes = 6*MaxPayloadBytes + 1024

// Keep the original JSON and request digest for existing coalescing rules.
func normalizeBacklogPolicy(input *c.ScheduleRequest) error {
	switch input.BacklogPolicy {
	case "", "coalesce":
		input.BacklogPolicy = ""
	case "skip_missed", "catch_up":
	default:
		return problem(422, "invalid_schedule", "未知的周期积压处理方式")
	}
	return nil
}

// The separate row ID and owner columns remain usable when the saved
// request cannot be decoded. Never expose its inputs or session fingerprint.
func readStoredSchedule(raw []byte, id string, anchor, now int64) (schedule, int64, bool) {
	var item schedule
	if json.Unmarshal(raw, &item) != nil || item.ID != id || !validID(item.DefinitionID) || !validScheduleIdentity(item) || normalizeBacklogPolicy(&item.ScheduleRequest) != nil {
		return schedule{}, 0, false
	}
	next, err := nextScheduleTime(item.ScheduleTiming, anchor, now)
	return item, next, err == nil
}

const maxScheduleDelegationDays = 90

func validScheduleIdentity(item schedule) bool {
	if item.DelegationDays == 0 {
		return draftETagPattern.MatchString(item.Fingerprint)
	}
	return item.DelegationDays > 0 && item.DelegationDays <= maxScheduleDelegationDays && item.Fingerprint == ""
}

func (h *handler) scheduleStore(r *http.Request) (*SQLStore, error) {
	store, ok := h.cfg.Store.(*SQLStore)
	if !ok || h.jobs == nil {
		return nil, problem(503, "schedules_unavailable", "周期调度尚未配置")
	}
	if platform.ValidAccessToken(platform.Bearer(r)) {
		return nil, problem(403, "connection_scope_denied", "周期调度仅支持浏览器会话")
	}
	return store, nil
}

func (h *handler) schedulePlan(ctx context.Context, p c.Principal, input c.ScheduleRequest) (plan, map[string]json.RawMessage, error) {
	current, err := h.plan(ctx, p, input.DefinitionID)
	if err != nil {
		return current, nil, err
	}
	if !pureJobCallable(current.root) || !pureJobCallable(current.implementation) {
		return current, nil, problem(422, "unsupported_schedule", "周期调度仅支持当前态纯计算")
	}
	values, err := buildInput(definitionCallable(current.root).Input, input.Input)
	return current, values, err
}

func (h *handler) createSchedule(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	store, err := h.scheduleStore(r)
	if err != nil {
		return err
	}
	var input c.ScheduleRequest
	if err := decodeRequest(w, r, &input); err != nil {
		return err
	}
	if err := normalizeBacklogPolicy(&input); err != nil {
		return err
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !requestKeyPattern.MatchString(key) {
		return problem(422, "invalid_idempotency_key", "周期规则的请求标识不合法")
	}
	now := time.Now().Unix()
	if !validID(input.DefinitionID) {
		return problem(422, "invalid_schedule", "周期规则需要有效的定义标识")
	}
	next, err := nextScheduleTime(input.ScheduleTiming, now, now)
	if err != nil {
		return err
	}
	check, err := platform.SessionRequest(r)
	if err != nil {
		return err
	}
	if check.Token == "" || check.AccessToken != "" {
		return problem(403, "connection_scope_denied", "周期调度仅支持浏览器会话")
	}
	item := schedule{ScheduleRequest: input, ID: c.NewID(), Fingerprint: sourceDigest(check.Token)}
	expires := p.ExpiresAt
	if input.DelegationDays != 0 {
		if input.DelegationDays < 1 || input.DelegationDays > maxScheduleDelegationDays {
			return problem(422, "invalid_schedule", "委托期限须为 1 至 90 天")
		}
		expires = now + int64(input.DelegationDays)*86400
		item.Fingerprint = ""
	}
	var identity, alternate []byte
	if key != "" {
		browser := sha256.Sum256([]byte(sourceDigest(check.Token) + ":" + key))
		delegated := sha256.Sum256([]byte("delegated:" + key))
		identity, alternate = browser[:], delegated[:]
		if input.DelegationDays > 0 {
			identity, alternate = delegated[:], browser[:]
		}
	}
	out := c.ScheduleSummary{ID: item.ID, DefinitionID: input.DefinitionID, ScheduleTiming: input.ScheduleTiming, BacklogPolicy: input.BacklogPolicy, NextAt: next, ExpiresAt: expires, DelegationDays: input.DelegationDays}
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	// A PostgreSQL NOWAIT read cannot see a newly inserted, uncommitted
	// guard. Publish the empty tenant guard before locking it so the first
	// schedule is fenced exactly like subsequent registrations. This row
	// carries no schedule state and stays in place even on rollback.
	if store.postgres {
		if _, err := store.DB.ExecContext(r.Context(), "INSERT INTO af_execution_job_admissions (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING", p.TenantID); err != nil {
			return err
		}
	}
	tx, err := store.DB.BeginTx(r.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.lockAdmission(r.Context(), tx, p.TenantID); err != nil {
		return err
	}
	// Lifecycle holds the Metadata definition row through its final impact
	// check. Keep the admission lock from this current read until commit.
	admission := context.WithValue(r.Context(), callableAdmissionKey{}, true)
	if _, _, err := h.schedulePlan(admission, p, input); err != nil {
		return err
	}
	if identity != nil {
		var storedID string
		var raw []byte
		var stopped bool
		err := tx.QueryRowContext(r.Context(), store.bind(`SELECT id,CASE WHEN OCTET_LENGTH(schedule_json)<=? THEN schedule_json END,next_at,expires_at,stopped FROM af_execution_schedules
 WHERE tenant_id=? AND subject_id=? AND request_identity IN (?,?)`), maxStoredScheduleBytes, p.TenantID, p.Subject, identity, alternate).Scan(&storedID, &raw, &out.NextAt, &out.ExpiresAt, &stopped)
		if err == nil {
			previous, _, valid := readStoredSchedule(raw, storedID, now, now)
			if !valid {
				return problem(409, "schedule_record_invalid", "原周期规则配置损坏，请使用新的请求标识")
			}
			if digest(previous.ScheduleRequest) != digest(input) {
				return problem(409, "idempotency_conflict", "请求标识已用于不同的周期规则")
			}
			if stopped {
				return problem(409, "schedule_stopped", "原周期规则已停止，请使用新的请求标识")
			}
			out.ID = previous.ID
			writeJSON(w, 200, out)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if expires <= out.NextAt {
		return problem(422, "invalid_schedule", "首次触发须在规则有效期内")
	}
	var count int
	if err := tx.QueryRowContext(r.Context(), store.bind(`SELECT COUNT(*) FROM af_execution_schedules WHERE tenant_id=? AND expires_at>?`), p.TenantID, now).Scan(&count); err != nil {
		return err
	}
	if count >= 32 {
		return problem(429, "schedule_limit", "当前租户的周期规则已达上限")
	}
	if input.DelegationDays > 0 {
		if err := h.session(r.Context(), r, p); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(r.Context(), store.bind(`INSERT INTO af_execution_schedules
 (tenant_id,subject_id,id,next_at,expires_at,schedule_json,request_identity) VALUES (?,?,?,?,?,?,?)`),
		p.TenantID, p.Subject, item.ID, out.NextAt, out.ExpiresAt, string(raw), identity); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	writeJSON(w, 201, out)
	return nil
}

func (h *handler) listSchedules(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	store, err := h.scheduleStore(r)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	rows, err := store.DB.QueryContext(r.Context(), store.bind(`SELECT id,next_at,expires_at,CASE WHEN OCTET_LENGTH(schedule_json)<=? THEN schedule_json END,last_due_at,last_outcome,last_job_id,retry_at
 FROM af_execution_schedules WHERE tenant_id=? AND subject_id=? AND expires_at>? AND stopped=FALSE ORDER BY next_at,id LIMIT 32`),
		maxStoredScheduleBytes, p.TenantID, p.Subject, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []c.ScheduleSummary{}
	for rows.Next() {
		var item c.ScheduleSummary
		var trigger c.ScheduleTrigger
		var raw []byte
		if err := rows.Scan(&item.ID, &item.NextAt, &item.ExpiresAt, &raw, &trigger.DueAt, &trigger.Outcome, &trigger.JobID, &trigger.RetryAt); err != nil {
			return err
		}
		saved, _, valid := readStoredSchedule(raw, item.ID, now, now)
		if valid {
			item.DefinitionID, item.ScheduleTiming = saved.DefinitionID, saved.ScheduleTiming
			item.BacklogPolicy = saved.BacklogPolicy
			item.DelegationDays = saved.DelegationDays
			if trigger.Outcome != "" {
				item.LastTrigger = &trigger
			}
		} else {
			item.Invalid = true
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"data": items})
	return nil
}

func (h *handler) deleteSchedule(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	store, err := h.scheduleStore(r)
	if err != nil {
		return err
	}
	_, err = store.DB.ExecContext(r.Context(), store.bind(`UPDATE af_execution_schedules SET stopped=TRUE,next_at=expires_at
 WHERE tenant_id=? AND subject_id=? AND id=?`), p.TenantID, p.Subject, r.PathValue("id"))
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *handler) runSchedules(ctx context.Context, store *SQLStore) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			step, cancel := context.WithTimeout(ctx, 10*time.Second)
			h.scheduleTick(step, store)
			cancel()
		}
	}
}

func (h *handler) scheduleTick(ctx context.Context, store *SQLStore) {
	_, _ = store.DB.ExecContext(ctx, store.bind(store.pick(
		"DELETE FROM af_execution_schedules WHERE expires_at<=UNIX_TIMESTAMP() LIMIT 32",
		`WITH expired AS (
 SELECT tenant_id,subject_id,id FROM af_execution_schedules
 WHERE expires_at<=UNIX_TIMESTAMP() ORDER BY expires_at LIMIT 32 FOR UPDATE SKIP LOCKED
)
DELETE FROM af_execution_schedules AS s USING expired AS e
 WHERE s.tenant_id=e.tenant_id AND s.subject_id=e.subject_id AND s.id=e.id`,
	)))
	var tenant, subject, id string
	var raw []byte
	var due, expires, claimTime int64
	err := store.DB.QueryRowContext(ctx, store.bind(`SELECT tenant_id,subject_id,id,next_at,expires_at,CASE WHEN OCTET_LENGTH(schedule_json)<=? THEN schedule_json END,UNIX_TIMESTAMP()
 FROM af_execution_schedules WHERE ready_at<=UNIX_TIMESTAMP() AND expires_at>UNIX_TIMESTAMP() AND stopped=FALSE ORDER BY ready_at,id LIMIT 1`), maxStoredScheduleBytes).
		Scan(&tenant, &subject, &id, &due, &expires, &raw, &claimTime)
	if err != nil {
		return
	}
	now := time.Unix(claimTime, 0).UTC()
	item, next, valid := readStoredSchedule(raw, id, due, claimTime)
	if !valid {
		// Keep the idempotency identity for an unprocessable stored rule.
		_, _ = store.DB.ExecContext(ctx, store.bind("UPDATE af_execution_schedules SET stopped=TRUE,next_at=expires_at WHERE tenant_id=? AND subject_id=? AND id=? AND next_at=?"), tenant, subject, id, due)
		return
	}
	record := Record{TenantID: tenant, SubjectID: subject,
		RequestKey: "schedule:" + id + ":" + strconv.FormatInt(due, 10), RequestHash: digest(item.ScheduleRequest),
		DeadlineAt: now, Job: &jobAdmission{SessionFingerprint: item.Fingerprint}}
	record.Job.ExpiresAt = now.Add(15 * time.Minute)
	if end := time.Unix(expires, 0); end.Before(record.Job.ExpiresAt) {
		record.Job.ExpiresAt = end
	}
	var p c.Principal
	if item.DelegationDays > 0 {
		record.Job.DelegatedScheduleID = id
		p = c.Principal{TenantID: tenant, Subject: subject, ExpiresAt: expires}
	} else {
		p, err = h.jobPrincipal(ctx, record)
	}
	if err == nil {
		var current plan
		current, record.Input, err = h.schedulePlan(ctx, p, item.ScheduleRequest)
		if err == nil {
			record.Root, record.Implementation = current.root, current.implementation
			record.Invocation = c.Invocation{ID: c.NewID(), DefinitionID: current.root.ID, DefinitionName: current.root.Name,
				Kind: current.root.Kind, Status: "queued", CreatedAt: now.Format(jobTimeLayout), Mode: c.InvocationModeCurrent,
				CodeDigest: sourceDigest(definitionCallable(current.implementation).Runtime.Source)}
		}
	}
	// Only an authoritative rejection consumes the occurrence. A transport or
	// authority outage must retain the original due time and idempotency key.
	if err != nil && !scheduleRejected(err) {
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		// The authority call may have consumed this tick's whole deadline.
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = store.DB.ExecContext(save, store.bind(`UPDATE af_execution_schedules
 SET last_due_at=?,last_outcome='retrying',last_job_id='',retry_at=LEAST(expires_at,UNIX_TIMESTAMP()+15)
 WHERE tenant_id=? AND subject_id=? AND id=? AND next_at=? AND ready_at<=UNIX_TIMESTAMP()
 AND stopped=FALSE AND expires_at>UNIX_TIMESTAMP()`), due, tenant, subject, id, due)
		return
	}
	outcome := "rejected"
	if err == nil {
		outcome = "queued"
	}
	if err == nil && item.BacklogPolicy != "" {
		following, err := nextScheduleTime(item.ScheduleTiming, due, due)
		if err != nil {
			return
		}
		if item.BacklogPolicy == "catch_up" {
			next = following
		} else if following <= now.Unix() {
			outcome = "missed"
		}
	}
	_ = store.advanceSchedule(ctx, record, id, due, next, outcome, item.BacklogPolicy == "catch_up")
}

// The schedule row is the owner's revocable grant. Job execution and result
// delivery re-read it, then run the ordinary current-user authorization plan.
func (h *handler) delegatedSchedulePrincipal(ctx context.Context, record Record) (c.Principal, error) {
	denied := problem(403, "schedule_delegation_unavailable", "周期委托已停止、到期或与任务不匹配")
	id := record.Job.DelegatedScheduleID
	store, ok := h.cfg.Store.(*SQLStore)
	if !ok || !validID(id) || record.Job.SessionFingerprint != "" || record.Job.Lifecycle != nil ||
		record.Invocation.Mode != c.InvocationModeCurrent || !pureJobCallable(record.Root) || !pureJobCallable(record.Implementation) ||
		!strings.HasPrefix(record.RequestKey, "schedule:"+id+":") {
		return c.Principal{}, denied
	}
	var raw []byte
	var expires int64
	err := store.DB.QueryRowContext(ctx, store.bind(`SELECT CASE WHEN OCTET_LENGTH(schedule_json)<=? THEN schedule_json END,expires_at FROM af_execution_schedules
 WHERE tenant_id=? AND subject_id=? AND id=? AND stopped=FALSE AND expires_at>UNIX_TIMESTAMP()`), maxStoredScheduleBytes, record.TenantID, record.SubjectID, id).Scan(&raw, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return c.Principal{}, denied
	}
	if err != nil {
		return c.Principal{}, problem(503, "schedule_authority_unavailable", "暂时无法核对周期委托")
	}
	var item schedule
	if json.Unmarshal(raw, &item) != nil || item.ID != id || item.DelegationDays == 0 || !validScheduleIdentity(item) ||
		item.DefinitionID != record.Root.ID || digest(item.ScheduleRequest) != record.RequestHash {
		return c.Principal{}, denied
	}
	return c.Principal{TenantID: record.TenantID, Subject: record.SubjectID, ExpiresAt: expires}, nil
}

func scheduleRejected(err error) bool {
	var api *apiError
	var access *platform.AccessError
	var status int
	if errors.As(err, &api) {
		status = api.status
	} else if errors.As(err, &access) {
		status = access.Status
	}
	switch status {
	case 400, 401, 403, 404, 409, 422:
		return true
	}
	return false
}

func (s *SQLStore) advanceSchedule(ctx context.Context, record Record, id string, due, next int64, outcome string, catchUp bool) error {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var locked int
	err = tx.QueryRowContext(ctx, s.bind(`SELECT 1 FROM af_execution_schedules
 WHERE tenant_id=? AND subject_id=? AND id=? AND next_at=? AND ready_at<=UNIX_TIMESTAMP()
 AND expires_at>UNIX_TIMESTAMP() AND stopped=FALSE FOR UPDATE`), record.TenantID, record.SubjectID, id, due).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var jobID string
	if outcome == "queued" {
		outcome, jobID, err = s.admitScheduledJob(ctx, tx, record, id)
		if err != nil {
			return err
		}
	}
	wait := catchUp && (outcome == "overlap" || outcome == "queue_full")
	if wait {
		next = due
		if outcome == "overlap" {
			outcome = "waiting_overlap"
		} else {
			outcome = "waiting_queue"
		}
	}
	result, err := tx.ExecContext(ctx, s.bind(`UPDATE af_execution_schedules SET next_at=?,last_due_at=?,last_outcome=?,last_job_id=?,
 retry_at=CASE WHEN ? THEN LEAST(expires_at,UNIX_TIMESTAMP()+15) ELSE 0 END WHERE tenant_id=? AND subject_id=? AND id=? AND expires_at>UNIX_TIMESTAMP()`),
		next, due, outcome, jobID, wait, record.TenantID, record.SubjectID, id)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) admitScheduledJob(ctx context.Context, tx *sql.Tx, record Record, scheduleID string) (string, string, error) {
	var active bool
	if err := tx.QueryRowContext(ctx, s.bind(`SELECT EXISTS(SELECT 1 FROM af_execution_invocations
 WHERE tenant_id=? AND subject_id=? AND request_key LIKE ? AND status IN ('queued','job_running','committing'))`),
		record.TenantID, record.SubjectID, "schedule:"+scheduleID+":%").Scan(&active); err != nil {
		return "", "", err
	}
	if active {
		return "overlap", "", nil
	}
	created, err := s.admitJobTx(ctx, tx, record)
	if err != nil {
		var failure *apiError
		if errors.As(err, &failure) && failure.code == "job_queue_full" {
			return "queue_full", "", nil
		}
		return "", "", err
	}
	jobID := record.Invocation.ID
	if !created {
		err = tx.QueryRowContext(ctx, s.bind("SELECT id FROM af_execution_invocations WHERE tenant_id=? AND subject_id=? AND request_key=?"), record.TenantID, record.SubjectID, record.RequestKey).Scan(&jobID)
	}
	return "queued", jobID, err
}
