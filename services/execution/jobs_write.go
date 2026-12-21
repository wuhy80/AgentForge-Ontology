package execution

import (
	"context"
	"encoding/json"
	"log"
	"math/rand/v2"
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
	}
	return true
}

func prepareJobPlan(record *Record, result c.ScriptExecutionResult) error {
	if err := constrainRecordWrite(*record, result); err != nil {
		return err
	}
	count := len(result.Operations) + len(result.Links) + len(result.LinkDeletes)
	if count > c.MaxBulkWriteItems {
		return problem(422, "invalid_write_plan", "异步动作写计划超过事务操作上限")
	}
	for _, definition := range []c.Definition{record.Root, record.Implementation} {
		call := definitionCallable(definition)
		if !call.AllowsLinkPlan(result.Links, result.LinkDeletes) {
			return problem(403, "data_scope_denied", "写入计划超出定义声明的关系操作范围")
		}
	}
	for i, op := range result.Operations {
		bound, ok := c.BindWriteOperation(definitionCallable(record.Root), definitionCallable(record.Implementation), op)
		if !ok {
			return problem(403, "data_scope_denied", "写入计划超出定义声明的数据操作范围")
		}
		result.Operations[i] = bound
	}
	record.Transaction = &c.WriteTransactionRequest{
		IdempotencyKey: "execution:" + record.Invocation.ID,
		Operations:     result.Operations,
		Links:          result.Links,
		LinkDeletes:    result.LinkDeletes,
	}
	record.PreparedOutput, record.Invocation.Output = record.Invocation.Output, nil
	record.Invocation.Status = "committing"
	record.Invocation.Transaction = &c.InvocationTransaction{Status: "pending", OperationCount: count}
	return nil
}

func (s *SQLStore) prepareWriteJob(ctx context.Context, record Record) (bool, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	result, err := s.DB.ExecContext(ctx, s.bind(`UPDATE af_execution_invocations
		SET status='committing', record_json=?, deadline_at=UTC_TIMESTAMP(6)+INTERVAL 30 SECOND
		WHERE tenant_id=? AND subject_id=? AND id=? AND status='job_running'
		AND job_attempt=? AND deadline_at>UTC_TIMESTAMP(6)`),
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
	submit := func() (c.WriteTransactionResult, error) {
		defer startJobStage(ctx, stageData)()
		return h.cfg.DataTransactions.Execute(callCtx, request)
	}
	result, err := submit()
	// Respect the Data admission delay, then back off with jitter to avoid
	// resynchronizing concurrent workers. The same resolution deadline applies
	// across all attempts. Never retry ambiguous responses here.
	for retry := 0; err == errDataAdmissionBusy && retry < 3; retry++ {
		delay := (time.Second << retry) + rand.N(250*time.Millisecond)
		select {
		case <-callCtx.Done():
			return
		case <-time.After(delay):
		}
		if h.checkJobAccess(callCtx, record) != nil || callCtx.Err() != nil {
			return
		}
		request.Lookup = request.Lookup || !time.Now().Before(record.Job.ExpiresAt)
		result, err = submit()
	}
	if err != nil || (result.Status != "committed" && result.Status != "failed") {
		return
	}
	record.Invocation.Transaction = &c.InvocationTransaction{
		Status: result.Status, Committed: result.Committed,
		OperationCount: len(record.Transaction.Operations) + len(record.Transaction.Links) + len(record.Transaction.LinkDeletes),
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
	endFinish := startJobStage(ctx, stageFinish)
	saved, err := h.cfg.Store.Finish(saveCtx, record)
	endFinish()
	noteJobSave(ctx, saved, err, record.Invocation.Status)
	if err != nil {
		log.Printf("execution write job completion failed: %T", err)
	}
}
