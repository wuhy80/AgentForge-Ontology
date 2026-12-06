package execution

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type asyncWriteJobStore interface {
	prepareWriteJob(context.Context, Record) (bool, error)
}

func (h *handler) asyncWritesReady() bool {
	_, durable := h.jobs.(asyncWriteJobStore)
	_, runner := h.cfg.Runner.(DataRunner)
	return durable && runner && dataTransactionsConfigured(h.cfg.DataTransactions)
}

func asyncWriteAction(root, implementation c.Definition) bool {
	if root.Kind != c.KindAction {
		return false
	}
	for _, definition := range []c.Definition{root, implementation} {
		call := definitionCallable(definition)
		if call == nil || call.SideEffects != "dataWrite" || !supportedSideEffects(call) {
			return false
		}
		for _, grant := range call.DataWrite {
			if grant.LinkID != "" {
				return false
			}
		}
	}
	return true
}

func prepareJobPlan(record *Record, result c.ScriptExecutionResult) error {
	if err := constrainRecordWrite(*record, result); err != nil {
		return err
	}
	if len(result.Operations) > c.MaxBulkWriteItems || len(result.Links)+len(result.LinkDeletes) != 0 {
		return problem(422, "invalid_write_plan", "异步动作写计划超限或包含关系写入")
	}
	for _, op := range result.Operations {
		for _, definition := range []c.Definition{record.Root, record.Implementation} {
			if !definitionCallable(definition).AllowsDataWrite(op.SchemaID, "", op.Operation) {
				return problem(403, "data_scope_denied", "写入计划超出定义声明的数据操作范围")
			}
		}
	}
	record.Transaction = &c.WriteTransactionRequest{
		IdempotencyKey: "execution:" + record.Invocation.ID,
		Operations:     result.Operations,
	}
	record.PreparedOutput, record.Invocation.Output = record.Invocation.Output, nil
	record.Invocation.Status = "committing"
	record.Invocation.Transaction = &c.InvocationTransaction{Status: "pending", OperationCount: len(result.Operations)}
	return nil
}

func (s *SQLStore) prepareWriteJob(ctx context.Context, record Record) (bool, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	result, err := s.DB.ExecContext(ctx, `UPDATE af_execution_invocations
		SET status='committing', record_json=?, deadline_at=UTC_TIMESTAMP(6)+INTERVAL 30 SECOND
		WHERE tenant_id=? AND subject_id=? AND id=? AND status='job_running'
		AND job_attempt=? AND deadline_at>UTC_TIMESTAMP(6)`,
		string(raw), record.TenantID, record.SubjectID, record.Invocation.ID, record.Invocation.Attempt)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (h *handler) resolveJobTransaction(ctx context.Context, record Record) {
	callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if record.Transaction == nil || !h.asyncWritesReady() || h.checkJobAccess(callCtx, record) != nil {
		return
	}
	request := c.ExecutionTransactionRequest{
		Session:      c.SessionCheck{Method: http.MethodGet, SessionFingerprint: record.Job.SessionFingerprint},
		InvocationID: record.Invocation.ID, DefinitionID: record.Root.ID, DefinitionDigest: digest(record.Root),
		ImplementationID: record.Implementation.ID, ImplementationDigest: digest(record.Implementation),
		Transaction: *record.Transaction,
		Lookup:      !time.Now().Before(record.Job.ExpiresAt),
	}
	if record.Root.Action != nil && record.Root.Action.RecordRead != nil {
		request.RecordRead = &c.ExecutionRecordWriteGuard{InstanceID: actionRecordInstanceID(record), ETag: record.RecordReadETag, Authorization: record.RecordReadAuthorization}
	}
	result, err := h.cfg.DataTransactions.Execute(callCtx, request)
	if err != nil || (result.Status != "committed" && result.Status != "failed") {
		return
	}
	record.Invocation.Transaction = &c.InvocationTransaction{
		Status: result.Status, Committed: result.Committed, OperationCount: len(record.Transaction.Operations),
	}
	record.Invocation.Error = nil
	if result.Committed {
		record.Invocation.Output = record.PreparedOutput
		closeJob(&record, "succeeded", "", "")
	} else {
		closeJob(&record, "failed", "transaction_failed", "事务未提交，所有写入已回滚")
		if result.Error != nil {
			record.Invocation.Error = result.Error
		}
	}
	record.PreparedOutput = nil
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if _, err := h.cfg.Store.Finish(saveCtx, record); err != nil {
		log.Printf("execution write job completion failed: %T", err)
	}
}
