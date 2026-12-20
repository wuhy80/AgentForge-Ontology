package execution

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

// RunWorker serves durable jobs without starting an HTTP listener.
func RunWorker(ctx context.Context, cfg Config) error {
	cfg.WorkerContext = ctx
	h := newExecutionHandler(cfg)
	if h.jobs == nil || cfg.Authorizer == nil || cfg.Metadata == nil {
		return errors.New("独立 Worker 缺少任务存储、运行器或授权配置")
	}
	h.runWorkers(ctx)
	return nil
}

func (h *handler) runWorkers(ctx context.Context) {
	var group sync.WaitGroup
	group.Go(func() { h.reapJobs(ctx) })
	if store, ok := h.cfg.Store.(*SQLStore); ok {
		group.Go(func() { h.runSchedules(ctx, store) })
	}
	for range cap(h.slots) {
		group.Go(func() { h.workJobs(ctx) })
	}
	group.Wait()
}

type jobAdmission struct {
	DelegatedScheduleID string        `json:"delegatedScheduleId,omitempty"`
	Lifecycle           *lifecycleJob `json:"lifecycle,omitempty"`
	SessionFingerprint  string        `json:"sessionFingerprint"`
	ExpiresAt           time.Time     `json:"expiresAt"`
}

func (h *handler) enqueueJob(w http.ResponseWriter, r *http.Request, p c.Principal, key, hash string, initial plan, input map[string]json.RawMessage) error {
	if h.jobs == nil {
		return problem(503, "async_unavailable", "持久任务尚未配置")
	}
	if asyncWriteAction(initial.root, initial.implementation) {
		if !h.asyncWritesReady() {
			return problem(503, "data_transactions_unavailable", "异步数据事务服务尚未配置")
		}
	} else if !pureJobCallable(initial.root) && !recordReadJobCallable(initial.root) ||
		!pureJobCallable(initial.implementation) && !recordReadJobCallable(initial.implementation) {
		return problem(422, "unsupported_async", "持久任务支持当前态纯计算和声明范围内的托管对象写入动作")
	}
	check, err := platform.SessionRequest(r)
	if err != nil {
		return err
	}
	if check.Token == "" {
		return problem(403, "connection_scope_denied", "持久任务仅支持浏览器会话")
	}
	fingerprint := sourceDigest(check.Token)
	now := time.Now().UTC()
	record := Record{TenantID: p.TenantID, SubjectID: p.Subject, RequestKey: key, RequestHash: hash,
		Root: initial.root, Implementation: initial.implementation, Input: input, DeadlineAt: now,
		Job: &jobAdmission{SessionFingerprint: fingerprint, ExpiresAt: now.Add(15 * time.Minute)},
		Invocation: c.Invocation{ID: c.NewID(), DefinitionID: initial.root.ID, DefinitionName: initial.root.Name,
			Kind: initial.root.Kind, Status: "queued", CreatedAt: now.Format(jobTimeLayout),
			CodeDigest: sourceDigest(definitionCallable(initial.implementation).Runtime.Source), Mode: c.InvocationModeCurrent}}
	if record.Root.Action != nil && record.Root.Action.RecordRead != nil {
		snapshot, err := h.actionRecordSnapshot(r.Context(), r, record)
		if err != nil {
			return err
		}
		if _, err := withActionRecord(record.Input, snapshot); err != nil {
			return err
		}
		record.RecordReadDigest = actionRecordDigest(snapshot)
	}
	claimed, err := h.jobs.admitJob(r.Context(), record)
	if err != nil {
		return err
	}
	if !claimed {
		previous, err := h.cfg.Store.FindKey(r.Context(), p.TenantID, p.Subject, key)
		if err != nil {
			return err
		}
		return h.replay(w, r, p, previous, hash)
	}
	return h.deliverJob(w, r, p, record)
}

func pureJobCallable(definition c.Definition) bool {
	callable := definitionCallable(definition)
	return callable != nil && (callable.SideEffects == "" || callable.SideEffects == "none") &&
		callable.RecordRead == nil && len(callable.DataWrite) == 0
}

func recordReadJobCallable(d c.Definition) bool {
	call := definitionCallable(d)
	return call != nil && call.RecordRead != nil && call.SideEffects == "none" && len(call.DataWrite) == 0
}

func (h *handler) jobActionRecord(ctx context.Context, record Record) (c.ActionRecordSnapshot, error) {
	check := c.SessionCheck{Method: http.MethodGet, SessionFingerprint: record.Job.SessionFingerprint}
	snapshot, err := h.readActionRecordSnapshot(ctx, check, record)
	if err == nil && (record.RecordReadDigest == "" || actionRecordDigest(snapshot) != record.RecordReadDigest) {
		err = problem(409, "record_changed", "当前记录已改变，请重新提交任务")
	}
	return snapshot, err
}

func (h *handler) jobPrincipal(ctx context.Context, record Record) (c.Principal, error) {
	if record.Job.DelegatedScheduleID != "" {
		return h.delegatedSchedulePrincipal(ctx, record)
	}
	session, err := h.cfg.SessionChecker.CheckSession(ctx, c.SessionCheck{Method: http.MethodGet, SessionFingerprint: record.Job.SessionFingerprint})
	if err != nil {
		return c.Principal{}, err
	}
	if !session.User.Enabled || session.User.ID != record.SubjectID || session.User.TenantID != record.TenantID || session.ExpiresAt <= time.Now().Unix() {
		return c.Principal{}, problem(401, "unauthenticated", "任务提交会话已失效")
	}
	return c.Principal{Subject: session.User.ID, TenantID: session.User.TenantID, ExpiresAt: session.ExpiresAt}, nil
}

func (h *handler) jobPlan(ctx context.Context, p c.Principal, record Record) error {
	if record.Job.Lifecycle != nil {
		binding := record.Job.Lifecycle
		if err := h.checkLifecycleBinding(ctx, p, record.Root.ID, *binding); err != nil {
			return err
		}
	}
	current, err := h.plan(ctx, p, record.Root.ID)
	if err != nil {
		return err
	}
	if digest(current.root) != digest(record.Root) || digest(current.implementation) != digest(record.Implementation) {
		return problem(409, "definition_changed", "任务的定义或实现已经改变")
	}
	if binding := record.Job.Lifecycle; binding != nil && len(binding.ComputeInputs) > 0 {
		snapshot, err := h.lifecycleRecordSnapshot(ctx, record)
		if err != nil {
			return err
		}
		if binding.SnapshotDigest == "" || actionRecordDigest(snapshot) != binding.SnapshotDigest {
			return problem(409, "lifecycle_record_changed", "阶段计算的记录已改变")
		}
	}

	return nil
}

func (h *handler) deliverJob(w http.ResponseWriter, r *http.Request, p c.Principal, record Record) error {
	if platform.ValidAccessToken(platform.Bearer(r)) {
		return problem(403, "connection_scope_denied", "持久任务仅允许浏览器会话读取")
	}
	if record.Invocation.Status == "committing" {
		return h.resolveDataTransaction(w, r, p, record, r.Method != http.MethodPost, 200)
	}
	status := http.StatusOK
	switch record.Invocation.Status {
	case "queued", "running":
		status = http.StatusAccepted
	case "succeeded":
		if _, err := h.jobPrincipal(r.Context(), record); err != nil {
			return err
		}
		if err := h.jobPlan(r.Context(), p, record); err != nil {
			return err
		}
		if record.Root.Action != nil && record.Root.Action.RecordRead != nil {
			if record.Transaction != nil {
				check := c.SessionCheck{Method: http.MethodGet, SessionFingerprint: record.Job.SessionFingerprint}
				if _, err := h.readActionRecordSnapshot(r.Context(), check, record); err != nil {
					return err
				}
			} else if _, err := h.jobActionRecord(r.Context(), record); err != nil {
				return err
			}
		}
	}
	w.Header().Set("Location", "/execution/invocations/"+record.Invocation.ID)
	writeJSON(w, status, record.Invocation)
	return nil
}

func (h *handler) cancelJob(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	if h.jobs == nil || !validID(r.PathValue("id")) {
		return sql.ErrNoRows
	}
	if platform.ValidAccessToken(platform.Bearer(r)) {
		return problem(403, "connection_scope_denied", "持久任务仅允许浏览器会话取消")
	}
	record, err := h.jobs.cancelJob(r.Context(), p.TenantID, p.Subject, r.PathValue("id"))
	if err != nil {
		return err
	}
	return h.deliverJob(w, r, p, record)
}

const jobTimeLayout = "2006-01-02T15:04:05.000000000Z"

func (h *handler) listJobs(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	if h.jobs == nil {
		return problem(503, "async_unavailable", "持久任务尚未配置")
	}
	if platform.ValidAccessToken(platform.Bearer(r)) {
		return problem(403, "connection_scope_denied", "任务列表仅支持浏览器会话")
	}
	created, id := "9999", ""
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		if len(cursor) > 128 {
			return problem(400, "invalid_cursor", "任务分页凭证无效")
		}
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		var ok bool
		created, id, ok = strings.Cut(string(raw), "/")
		_, timeErr := time.Parse(time.RFC3339Nano, created)
		if err != nil || timeErr != nil || !ok || len(id) != 36 || !validID(id) {
			return problem(400, "invalid_cursor", "任务分页凭证无效")
		}
	}
	const limit = 20
	items, err := h.jobs.listJobs(r.Context(), p.TenantID, p.Subject, created, id, limit+1)
	if err != nil {
		return err
	}
	out := c.InvocationPage{Data: items[:min(len(items), limit)]}
	if len(items) > limit {
		last := out.Data[limit-1]
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(last.CreatedAt + "/" + last.ID))
	}
	writeJSON(w, 200, out)
	return nil
}

// Give each poll its own phase so regularly arriving jobs don't always
// reach the same worker first. The mean idle interval stays at one second.
func jobPollInterval() time.Duration {
	return 750*time.Millisecond + rand.N(500*time.Millisecond)
}

// A worker awaiting local container cleanup may still confirm an existing
// write. Leave queued and expired compute leases for healthy workers.
type jobCleanupRunner interface {
	cleanupPending() bool
	recoverContainers(context.Context) error
}

func (h *handler) leaseWorkerJob(ctx context.Context) (Record, error) {
	if runner, ok := h.cfg.Runner.(jobCleanupRunner); ok && runner.cleanupPending() {
		return h.jobs.leaseCommittingJob(ctx)
	}
	return h.jobs.leaseJob(ctx)
}

func (h *handler) workJobs(ctx context.Context) {
	timer := time.NewTimer(jobPollInterval())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		ready, err := h.jobs.hasReadyJob(checkCtx)
		cancel()
		if err != nil || !ready {
			timer.Reset(jobPollInterval())
			continue
		}
		// Idle polling does not occupy synchronous execution slots. Once
		// work exists, wait for a slot before taking the authoritative lease.
		select {
		case h.slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		claimCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		record, err := h.leaseWorkerJob(claimCtx)
		stop()
		if err == nil {
			created, _ := time.Parse(time.RFC3339Nano, record.Invocation.CreatedAt)
			log.Printf("execution job claimed attempt=%d queue_age_ms=%d", record.Invocation.Attempt, time.Since(created).Milliseconds())
			h.runJob(ctx, record)
		} else if ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("execution job lease failed: %T", err)
		}
		<-h.slots
		// Retry local cleanup without holding a lease, a database transaction
		// or a synchronous slot. A failed cleanup leaves the gate closed.
		if errors.Is(err, sql.ErrNoRows) {
			if runner, ok := h.cfg.Runner.(jobCleanupRunner); ok && runner.cleanupPending() {
				recoveryCtx, stop := context.WithTimeout(ctx, 5*time.Second)
				_ = runner.recoverContainers(recoveryCtx)
				stop()
			}
		}
		// Probe for a backlog after returning the slot. A lost lease race
		// or storage error must still back off, even when work was visible.
		if err == nil {
			timer.Reset(0)
		} else {
			timer.Reset(jobPollInterval())
		}
	}
}

func closeJob(record *Record, status, code, message string) {
	record.Invocation.Status = status
	record.Invocation.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if code != "" {
		record.Invocation.Error = &c.Error{Code: code, Message: message}
	}
}

func (h *handler) runJob(ctx context.Context, record Record) {
	if h.jobTimingLog != nil {
		timings := &jobTimings{started: time.Now()}
		ctx = context.WithValue(ctx, jobTimingKey{}, timings)
		defer timings.report(h.jobTimingLog, record.Invocation.Status == "committing", record.Invocation.Attempt)
	}
	leaseCtx, cancelLease := context.WithCancel(ctx)
	defer cancelLease()
	runCtx, cancel := context.WithTimeout(leaseCtx, 50*time.Second)
	defer cancel()
	if record.Invocation.Status == "committing" {
		h.resolveJobTransaction(runCtx, record)
		return
	}
	go h.monitorJobLease(leaseCtx, cancelLease, record)
	h.computeJob(runCtx, &record)
	if leaseCtx.Err() != nil {
		return // A replacement worker can reclaim the expired lease.
	}
	saveCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if record.Invocation.Status == "committing" {
		store := h.jobs.(asyncWriteJobStore)
		endPrepare := startJobStage(ctx, stagePrepare)
		saved, err := store.prepareWriteJob(saveCtx, record)
		endPrepare()
		if err != nil {
			log.Printf("execution write job preparation failed: %T", err)
		}
		if saved && err == nil {
			h.resolveJobTransaction(ctx, record)
		}
		return
	}
	endFinish := startJobStage(ctx, stageFinish)
	saved, err := h.jobs.finishJob(saveCtx, record)
	endFinish()
	noteJobSave(ctx, saved, err, record.Invocation.Status)
	if err != nil {
		log.Printf("execution job completion failed: %T", err)
		return
	}
	if !saved {
		return
	}
	created, _ := time.Parse(time.RFC3339Nano, record.Invocation.CreatedAt)
	code := ""
	if record.Invocation.Error != nil {
		code = record.Invocation.Error.Code
	}
	log.Printf("execution job attempt=%d status=%s code=%s age_ms=%d", record.Invocation.Attempt,
		record.Invocation.Status, code, time.Since(created).Milliseconds())
}

func (h *handler) monitorJobLease(ctx context.Context, cancel context.CancelFunc, record Record) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		checkCtx, stop := context.WithTimeout(ctx, 2*time.Second)
		active, err := h.jobs.jobActive(checkCtx, record)
		stop()
		if err != nil || !active {
			cancel()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *handler) computeJob(ctx context.Context, record *Record) {
	if record.Invocation.Attempt > 3 || time.Now().After(record.Job.ExpiresAt) {
		closeJob(record, "failed", "job_retry_exhausted", "任务已超过执行期限或尝试次数")
		return
	}
	if err := h.checkJobAccess(ctx, *record); err != nil {
		failJobAccess(record, err)
		return
	}
	runtime := definitionCallable(record.Implementation).Runtime
	readinessCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	endReady := startJobStage(ctx, stageReady)
	image, err := readyRuntime(readinessCtx, h.cfg.Runner, runtime.Language)
	endReady()
	cancel()
	if err != nil {
		retryJob(record, "runtime_unavailable", "运行器尚未就绪")
		return
	}
	if err := h.checkJobAccess(ctx, *record); err != nil {
		failJobAccess(record, err)
		return
	}
	input := record.Input
	if record.Root.Action != nil && record.Root.Action.RecordRead != nil {
		snapshot, err := h.jobActionRecord(ctx, *record)
		if err != nil {
			failJobAccess(record, err)
			return
		}
		input, err = withActionRecord(record.Input, snapshot)
		if asyncWriteAction(record.Root, record.Implementation) {
			record.RecordReadETag, record.RecordReadAuthorization = snapshot.ETag, snapshot.Authorization
		}
		if err != nil {
			closeJob(record, "failed", "record_read_unavailable", "当前记录无法传入运行器")
			return
		}
	}
	scriptCtx, stop := context.WithTimeout(ctx, time.Duration(runtime.TimeoutSeconds)*time.Second)
	var result c.ScriptExecutionResult
	write := asyncWriteAction(record.Root, record.Implementation)
	if write && !h.asyncWritesReady() {
		stop()
		retryJob(record, "data_transactions_unavailable", "异步数据事务服务尚未配置")
		return
	}
	endRunner := startJobStage(ctx, stageRunner)
	if write {
		result, err = h.cfg.Runner.(DataRunner).RunWithData(scriptCtx, runtime, input, image)
	} else {
		result.Output, err = h.cfg.Runner.Run(scriptCtx, runtime, input, image)
	}
	endRunner()
	stop()
	if err != nil {
		var failure *RunError
		if errors.As(err, &failure) {
			switch failure.Code {
			case "runtime_unavailable", "cleanup_unconfirmed":
				retryJob(record, failure.Code, failure.Message)
			default:
				closeJob(record, failure.Status, failure.Code, failure.Message)
			}
		} else {
			closeJob(record, "failed", "runtime_failed", "任务计算失败")
		}
		return
	}
	output, err := buildOutput(definitionCallable(record.Root).Output, result.Output)
	if err != nil {
		closeJob(record, "failed", "invalid_output", "函数输出未通过声明校验")
		return
	}
	if err := h.checkJobAccess(ctx, *record); err != nil {
		failJobAccess(record, err)
		return
	}
	if record.Root.Action != nil && record.Root.Action.RecordRead != nil {
		if _, err := h.jobActionRecord(ctx, *record); err != nil {
			failJobAccess(record, err)
			return
		}
	}
	record.Invocation.Output = output
	record.ImageID = image
	if asyncWriteAction(record.Root, record.Implementation) && len(result.Operations)+len(result.Links)+len(result.LinkDeletes) > 0 {
		if err := prepareJobPlan(record, result); err != nil {
			record.Invocation.Output = nil
			closeJob(record, "failed", "data_scope_denied", "写计划超出异步动作声明范围")
		}
		return
	}
	closeJob(record, "succeeded", "", "")
}

func (h *handler) checkJobAccess(ctx context.Context, record Record) error {
	defer startJobStage(ctx, stageAccess)()
	p, err := h.jobPrincipal(ctx, record)
	if err == nil {
		err = h.jobPlan(ctx, p, record)
	}
	return err
}

func failJobAccess(record *Record, err error) {
	if temporaryJobError(err) {
		retryJob(record, "job_authority_unavailable", "暂时无法确认任务权限或定义")
		return
	}
	closeJob(record, "failed", "authorization_or_definition_changed", "任务会话、权限或定义无法复核")
}

func temporaryJobError(err error) bool {
	var api *apiError
	var authority *platform.AccessError
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &api) && api.status >= 500 ||
		errors.As(err, &authority) && authority.Status >= 500
}

func retryJob(record *Record, code, message string) {
	delay := time.Duration(5*record.Invocation.Attempt) * time.Second
	if record.Invocation.Attempt >= 3 || !time.Now().Add(delay).Before(record.Job.ExpiresAt) {
		closeJob(record, "failed", code, message)
		return
	}
	record.Invocation.Status = "queued"
	record.Invocation.Error = &c.Error{Code: code, Message: message}
}
