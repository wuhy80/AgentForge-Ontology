package execution

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type lifecycleJob struct {
	LinkID         string            `json:"linkId,omitempty"`
	EventType      string            `json:"eventType,omitempty"`
	ComputeInputs  map[string]string `json:"computeInputs,omitempty"`
	SnapshotDigest string            `json:"snapshotDigest,omitempty"`
	SchemaID       string            `json:"schemaId"`
	StageID        string            `json:"stageId"`
	Retry          int               `json:"retry,omitempty"`
	// A new generation resets Attempt. Preserve whether earlier generations
	// were all canceled before any worker obtained a lease.
	NeverPreviouslyClaimed bool `json:"neverPreviouslyClaimed,omitempty"`
}

func (h *handler) lifecycleCompute(w http.ResponseWriter, r *http.Request) {
	token := h.cfg.ServiceToken
	if len(token) < 32 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
		writeProblem(w, problem(401, "unauthorized", "内部服务凭据无效"))
		return
	}
	var delivery c.LifecycleComputeDelivery
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	tenant := r.Header.Get("X-Tenant-ID")
	if err := json.NewDecoder(r.Body).Decode(&delivery); err != nil || !validID(tenant) ||
		!validID(delivery.Event.ActorID) || !validID(delivery.Event.RunID) || !validID(delivery.SchemaID) ||
		!validID(delivery.Event.ToStageID) ||
		!validID(delivery.Event.ComputeFunctionID) || !draftETagPattern.MatchString(delivery.SessionFingerprint) ||
		len(delivery.Event.ComputeInputs) > c.MaxLifecycleComputeInputs || delivery.Retry < 0 || delivery.ExpiresAt.After(time.Now().Add(16*time.Minute)) {
		writeProblem(w, problem(422, "invalid_lifecycle_delivery", "流转任务投递参数无效"))
		return
	}
	record, err := h.admitLifecycleCompute(r.Context(), tenant, delivery)
	if err != nil {
		writeProblem(w, err)
		return
	}
	status := c.LifecycleComputeStatus{InvocationID: record.Invocation.ID, Status: record.Invocation.Status}
	if record.Invocation.Error != nil {
		status.FailureCode = record.Invocation.Error.Code
	}
	writeJSON(w, 200, status)
}

func (h *handler) admitLifecycleCompute(ctx context.Context, tenant string, delivery c.LifecycleComputeDelivery) (Record, error) {
	if h.jobs == nil {
		return Record{}, problem(503, "async_unavailable", "持久任务尚未配置")
	}
	event := delivery.Event
	key := "lifecycle/" + event.RunID
	previous, err := h.cfg.Store.FindKey(ctx, tenant, event.ActorID, key)
	if err == nil {
		if !matchesLifecycleDelivery(previous, delivery) {
			return Record{}, problem(409, "job_key_conflict", "流转任务标识冲突")
		}
		if delivery.Retry <= previous.Job.Lifecycle.Retry || previous.Invocation.Status == "succeeded" ||
			previous.Invocation.Status == "queued" || previous.Invocation.Status == "running" {
			return previous, nil
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Record{}, err
	}
	if errors.Is(err, sql.ErrNoRows) && delivery.Retry > 0 {
		return Record{}, problem(409, "job_history_expired", "阶段计算记录已超过保留期限")
	}
	now := time.Now().UTC()
	binding := lifecycleJob{SchemaID: delivery.SchemaID, StageID: event.ToStageID, Retry: delivery.Retry, ComputeInputs: event.ComputeInputs, EventType: event.EventType, LinkID: event.LinkID}
	record := Record{TenantID: tenant, SubjectID: event.ActorID, RequestKey: key, RequestHash: digest(event),
		DeadlineAt: now, Input: map[string]json.RawMessage{},
		Job: &jobAdmission{SessionFingerprint: delivery.SessionFingerprint, ExpiresAt: delivery.ExpiresAt, Lifecycle: &binding}}
	if !now.Before(delivery.ExpiresAt) {
		return Record{}, problem(409, "job_expired", "流转任务授权已过期")
	}
	p, err := h.jobPrincipal(ctx, record)
	if err != nil {
		return Record{}, err
	}
	if err := h.checkLifecycleBinding(ctx, p, event.ComputeFunctionID, binding); err != nil {
		return Record{}, err
	}
	current, err := h.plan(ctx, p, event.ComputeFunctionID)
	if err != nil {
		return Record{}, err
	}
	if current.root.Kind != c.KindFunction || !pureJobCallable(current.root) || len(current.root.Function.Input) != len(binding.ComputeInputs) {
		return Record{}, problem(422, "invalid_lifecycle_function", "阶段计算需要输入匹配的纯计算函数")
	}
	record.Root, record.Implementation = current.root, current.implementation
	record.Invocation = c.Invocation{ID: event.RunID, DefinitionID: current.root.ID, DefinitionName: current.root.Name,
		Kind: c.KindFunction, Status: "queued", CreatedAt: now.Format(jobTimeLayout), Mode: c.InvocationModeCurrent,
		CodeDigest: sourceDigest(current.root.Function.Runtime.Source)}
	if len(binding.ComputeInputs) > 0 {
		snapshot, err := h.lifecycleRecordSnapshot(ctx, record)
		if err != nil {
			return Record{}, err
		}
		binding.SnapshotDigest = actionRecordDigest(snapshot)
		if previous.Job != nil && previous.Job.Lifecycle.SnapshotDigest != binding.SnapshotDigest {
			return Record{}, problem(409, "lifecycle_record_changed", "阶段计算的记录已改变")
		}
		values := make(map[string]json.RawMessage, len(binding.ComputeInputs))
		for _, param := range current.root.Function.Input {
			value := snapshot.Values[binding.ComputeInputs[param.ID]]
			if !json.Valid(value) {
				return Record{}, problem(422, "invalid_lifecycle_inputs", "阶段计算字段与输入声明不符")
			}
			values[param.ID] = value
		}
		record.Input, err = buildInput(current.root.Function.Input, values)
		if err != nil {
			return Record{}, err
		}
	}
	if previous.Job != nil {
		store, ok := h.jobs.(interface {
			retryLifecycleJob(context.Context, Record) error
		})
		if !ok {
			return Record{}, problem(503, "async_unavailable", "持久任务尚未配置")
		}
		if err := store.retryLifecycleJob(ctx, record); err != nil {
			return Record{}, err
		}
		return h.cfg.Store.FindKey(ctx, tenant, event.ActorID, key)
	}
	claimed, err := h.jobs.admitJob(ctx, record)
	if err != nil {
		return Record{}, err
	}
	if !claimed {
		previous, err := h.cfg.Store.FindKey(ctx, tenant, event.ActorID, key)
		if err == nil && !matchesLifecycleDelivery(previous, delivery) {
			return Record{}, problem(409, "job_key_conflict", "流转任务标识冲突")
		}
		return previous, err
	}
	return record, nil
}

func matchesLifecycleDelivery(record Record, delivery c.LifecycleComputeDelivery) bool {
	return record.Job != nil && record.Job.Lifecycle != nil && record.Invocation.ID == delivery.Event.RunID &&
		record.RequestHash == digest(delivery.Event) && record.Job.Lifecycle.SchemaID == delivery.SchemaID
}

func (h *handler) checkLifecycleBinding(ctx context.Context, p c.Principal, functionID string, binding lifecycleJob) error {
	if h.cfg.Metadata == nil {
		return problem(503, "metadata_unavailable", "定义服务未配置")
	}
	operation := ""
	switch binding.EventType {
	case c.LifecycleLinkCreated:
		operation = "link.create"
	case c.LifecycleLinkDeleted:
		operation = "link.delete"
	}
	if operation != "" {
		if !validID(binding.LinkID) {
			return problem(409, "lifecycle_binding_changed", "无法核对触发计算的关系")
		}
		link, err := h.cfg.Metadata.Current(ctx, p.TenantID, binding.LinkID)
		if err != nil {
			return err
		}
		d := link.Definition
		if link.Status != "active" || d.Kind != c.KindLink || d.ID != binding.LinkID || d.TenantID != p.TenantID || d.Link == nil ||
			(d.Link.SourceSchemaID != binding.SchemaID && d.Link.TargetSchemaID != binding.SchemaID) || d.Link.StorageBinding == nil || d.Link.StorageBinding.Mode != "managed" {
			return problem(409, "lifecycle_binding_changed", "触发计算的关系已改变")
		}
		if err := h.authorizeOperation(ctx, p, operation, c.KindLink, binding.LinkID); err != nil {
			return err
		}
	} else if binding.LinkID != "" {
		return problem(409, "lifecycle_binding_changed", "计算事件的关系绑定无效")
	}
	current, err := h.cfg.Metadata.Current(ctx, p.TenantID, binding.SchemaID)
	if err != nil {
		return err
	}
	d := current.Definition
	if current.Status == "active" && d.ID == binding.SchemaID && d.TenantID == p.TenantID && d.Schema != nil && d.Schema.Lifecycle != nil {
		for _, stage := range d.Schema.Lifecycle.Stages {
			if stage.ID == binding.StageID && stage.ComputesOn(binding.EventType) && stage.ComputeFunctionID == functionID && maps.Equal(stage.ComputeInputs, binding.ComputeInputs) {
				return nil
			}
		}
	}
	return problem(409, "lifecycle_binding_changed", "目标阶段的计算配置已变更")
}

func (h *handler) lifecycleRecordSnapshot(ctx context.Context, record Record) (c.ActionRecordSnapshot, error) {
	client, ok := h.cfg.DataTransactions.(lifecycleRecordClient)
	if !ok || !dataTransactionsConfigured(h.cfg.DataTransactions) {
		return c.ActionRecordSnapshot{}, problem(503, "record_read_unavailable", "阶段计算记录读取服务尚未配置")
	}
	return client.ReadLifecycleRecord(ctx, c.LifecycleRecordInputRequest{
		SchemaID: record.Job.Lifecycle.SchemaID, RunID: record.Invocation.ID,
		SessionFingerprint: record.Job.SessionFingerprint,
	})
}

func lifecycleJobGeneration(record Record) int {
	if record.Job != nil && record.Job.Lifecycle != nil {
		return record.Job.Lifecycle.Retry
	}
	return 0
}

func (s *SQLStore) retryLifecycleJob(ctx context.Context, record Record) error {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO af_execution_job_admissions (tenant_id) VALUES (?)
		ON DUPLICATE KEY UPDATE tenant_id=tenant_id`, record.TenantID); err != nil {
		return err
	}
	previous, err := scanRecord(tx.QueryRowContext(ctx, `SELECT record_json FROM af_execution_invocations
		WHERE tenant_id=? AND subject_id=? AND id=? AND `+retainedJob+` FOR UPDATE`,
		record.TenantID, record.SubjectID, record.Invocation.ID))
	if err != nil {
		return err
	}
	switch previous.Invocation.Status {
	case "failed", "timed_out", "canceled", "interrupted":
		if lifecycleJobGeneration(previous) >= lifecycleJobGeneration(record) {
			return nil
		}
	default:
		return nil
	}
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM af_execution_invocations
		WHERE tenant_id=? AND (status IN ('queued','job_running') OR (status='committing' AND job_created IS NOT NULL))`, record.TenantID).Scan(&pending); err != nil {
		return err
	}
	if pending >= 32 {
		return problem(429, "job_queue_full", "当前租户待处理任务已满，请稍后重试")
	}
	record.Invocation.CreatedAt = previous.Invocation.CreatedAt
	record.Invocation.FirstClaimedAt = previous.Invocation.FirstClaimedAt
	record.Job.Lifecycle.NeverPreviouslyClaimed = awaitingFirstClaim(previous)
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE af_execution_invocations SET status='queued',job_attempt=0,
		deadline_at=UTC_TIMESTAMP(6),job_purge_at=NULL,record_json=? WHERE tenant_id=? AND subject_id=? AND id=?`,
		string(raw), record.TenantID, record.SubjectID, record.Invocation.ID)
	if err != nil {
		return err
	}
	return tx.Commit()
}
