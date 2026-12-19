// Package execution owns callable invocation and durable execution evidence.
// It accesses identity and metadata only through their public/internal contracts.
package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

type Config struct {
	WorkerContext    context.Context
	ExternalWorkers  bool
	Store            Store
	Authorizer       platform.Authorizer
	SessionChecker   platform.SessionChecker
	Metadata         MetadataReader
	Runner           Runner
	MaxConcurrent    int
	DataTransactions DataTransactionClient
	ServiceToken     string
}

type handler struct {
	cfg          Config
	slots        chan struct{}
	jobs         jobStore
	jobTimingLog *log.Logger
}
type apiError struct {
	status        int
	code, message string
}

func (e *apiError) Error() string                    { return e.code + ": " + e.message }
func problem(status int, code, message string) error { return &apiError{status, code, message} }
func digest(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
func sourceDigest(source string) string {
	s := sha256.Sum256([]byte(source))
	return hex.EncodeToString(s[:])
}
func validID(id string) bool {
	return id != "" && id != "*" && len(id) <= 128 && utf8.ValidString(id) && strings.TrimSpace(id) == id && strings.IndexFunc(id, unicode.IsControl) < 0 && !strings.ContainsAny(id, "/\\?#")
}

var requestKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
var draftETagPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func newExecutionHandler(cfg Config) *handler {
	limit := cfg.MaxConcurrent
	if limit <= 0 || limit > 4 {
		limit = 4
	}
	h := &handler{cfg: cfg, slots: make(chan struct{}, limit)}
	if (cfg.WorkerContext != nil || cfg.ExternalWorkers) && cfg.SessionChecker != nil && cfg.Runner != nil {
		h.jobs, _ = cfg.Store.(jobStore)
		if cfg.WorkerContext != nil && !cfg.ExternalWorkers && os.Getenv("ONTOLOGY_EXECUTION_JOB_TIMINGS") == "1" {
			h.jobTimingLog = log.Default()
		}
	}
	return h
}

func NewHandler(cfg Config) http.Handler {
	h := newExecutionHandler(cfg)
	if h.jobs != nil && !cfg.ExternalWorkers && cfg.WorkerContext != nil {
		go h.runWorkers(cfg.WorkerContext)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /readyz", h.ready)
	mux.HandleFunc("GET /execution/capabilities", h.wrap(h.capabilities))
	mux.HandleFunc("POST /execution/source-tools", h.wrap(h.sourceTools))
	mux.HandleFunc("POST /execution/invocations", h.wrap(h.invoke))
	mux.HandleFunc("GET /execution/invocations", h.wrap(h.listJobs))
	mux.HandleFunc("GET /execution/invocations/{id}", h.wrap(h.get))
	mux.HandleFunc("DELETE /execution/invocations/{id}", h.wrap(h.cancelJob))
	mux.HandleFunc("POST /execution/schedules", h.wrap(h.createSchedule))
	mux.HandleFunc("GET /execution/schedules", h.wrap(h.listSchedules))
	mux.HandleFunc("DELETE /execution/schedules/{id}", h.wrap(h.deleteSchedule))
	mux.HandleFunc("GET /internal/definitions/{id}/execution-impact", h.definitionExecutionImpact)
	mux.HandleFunc("POST /internal/lifecycle-computations", h.lifecycleCompute)
	return mux
}

func (h *handler) definitionExecutionImpact(w http.ResponseWriter, r *http.Request) {
	token := h.cfg.ServiceToken
	if len(token) < 32 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
		writeProblem(w, problem(401, "unauthorized", "内部服务凭据无效"))
		return
	}
	tenant, id := r.Header.Get("X-Tenant-ID"), r.PathValue("id")
	if !validID(tenant) || !validID(id) {
		writeProblem(w, problem(422, "invalid_definition_impact", "租户或定义标识无效"))
		return
	}
	store, ok := h.cfg.Store.(interface {
		hasUnfinishedDefinitionInvocation(context.Context, string, string) (bool, error)
		hasActiveDefinitionSchedule(context.Context, string, string, bool) (bool, error)
	})
	if ok {
		impact := map[string]bool{"writeAdmissionFence": true, "draftAdmissionFence": true}
		if mode := r.URL.Query().Get("schedules"); mode != "" {
			if mode != "final" && mode != "preview" {
				writeProblem(w, problem(422, "invalid_definition_impact", "周期规则检查模式无效"))
				return
			}
			active, err := store.hasActiveDefinitionSchedule(r.Context(), tenant, id, mode == "final")
			if err != nil {
				var conflict *apiError
				if errors.As(err, &conflict) {
					writeProblem(w, conflict)
				} else {
					writeProblem(w, problem(503, "execution_impact_unavailable", "无法复核周期规则"))
				}
				return
			}
			impact["activeSchedule"] = active
			if r.URL.Query().Get("schedulesOnly") == "true" {
				writeJSON(w, 200, impact)
				return
			}
		}
		if pending, err := store.hasUnfinishedDefinitionInvocation(r.Context(), tenant, id); err == nil {
			impact["pending"] = pending
			impact["pendingReferencesChecked"] = true
			writeJSON(w, 200, impact)
			return
		}
	}
	writeProblem(w, problem(503, "execution_impact_unavailable", "无法复核未完成执行"))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func writeProblem(w http.ResponseWriter, err error) {
	var ae *apiError
	if errors.As(err, &ae) {
		writeJSON(w, ae.status, c.Error{Code: ae.code, Message: ae.message})
		return
	}
	var access *platform.AccessError
	if errors.As(err, &access) && (access.Status == 401 || access.Status == 403 || access.Status == 422 || access.Status == 503) {
		writeJSON(w, access.Status, c.Error{Code: access.Code, Message: access.Message})
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, 404, c.Error{Code: "not_found", Message: "未找到当前账号的执行记录"})
		return
	}
	writeJSON(w, 500, c.Error{Code: "execution_error", Message: "执行记录处理失败，请使用原请求标识核对状态"})
}

func (h *handler) wrap(next func(http.ResponseWriter, *http.Request, c.Principal) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := platform.Principal(r)
		if !ok || !validID(p.TenantID) || !validID(p.Subject) || p.ExpiresAt <= time.Now().Unix() {
			writeProblem(w, problem(401, "unauthenticated", "请登录后继续"))
			return
		}
		if err := h.session(r.Context(), r, p); err != nil {
			writeProblem(w, err)
			return
		}
		if err := next(w, r, p); err != nil {
			writeProblem(w, err)
		}
	}
}

func (h *handler) session(ctx context.Context, r *http.Request, p c.Principal) error {
	if h.cfg.SessionChecker == nil {
		return problem(503, "identity_unavailable", "身份服务未配置")
	}
	check, err := platform.SessionRequest(r)
	if err != nil {
		return err
	}
	session, err := h.cfg.SessionChecker.CheckSession(ctx, check)
	if err != nil {
		return err
	}
	if !session.User.Enabled || session.User.ID != p.Subject || session.User.TenantID != p.TenantID || session.ExpiresAt <= time.Now().Unix() {
		return problem(401, "unauthenticated", "登录已失效，请重新登录")
	}
	return nil
}

func (h *handler) authorize(ctx context.Context, p c.Principal, kind c.Kind, id string) error {
	operation := "function.invoke"
	if kind == c.KindAction {
		operation = "action.invoke"
	} else if kind != c.KindFunction {
		return problem(404, "not_found", "未找到可调用的当前定义")
	}
	return h.authorizeOperation(ctx, p, operation, kind, id)
}

func (h *handler) authorizeOperation(ctx context.Context, p c.Principal, operation string, kind c.Kind, id string) error {
	if h.cfg.Authorizer == nil {
		return problem(503, "authorization_unavailable", "授权服务未配置")
	}
	decision, err := h.cfg.Authorizer.Authorize(ctx, p, c.AuthorizationRequest{Operation: operation, ResourceID: id, Kind: kind})
	if err != nil {
		return err
	}
	if !decision.Allow {
		return problem(403, "forbidden", "无权调用此定义或读取其执行结果")
	}
	if decision.State == "" {
		return problem(503, "authorization_unavailable", "无法确认当前授权状态")
	}
	if decision.RowFilter != nil || decision.NewRowFilter != nil || !wholeFields(decision.ReadFields) || !wholeFields(decision.WriteFields) {
		return problem(422, "unsupported_authorization", "调用权限暂不支持行条件或参数字段投影")
	}
	return nil
}
func wholeFields(fields []string) bool {
	return len(fields) == 0 || len(fields) == 1 && fields[0] == "*"
}

type plan struct{ root, implementation c.Definition }

func definitionCallable(d c.Definition) *c.Callable {
	if d.Kind == c.KindFunction {
		return d.Function
	}
	if d.Kind == c.KindAction {
		return d.Action
	}
	return nil
}

func (h *handler) plan(ctx context.Context, p c.Principal, id string) (plan, error) {
	var out plan
	if h.cfg.Metadata == nil {
		return out, problem(503, "metadata_unavailable", "定义服务未配置")
	}
	current, err := h.cfg.Metadata.Current(ctx, p.TenantID, id)
	if err != nil {
		return out, err
	}
	out.root = current.Definition
	if current.Status != "active" || out.root.ID != id || out.root.TenantID != p.TenantID {
		return out, problem(404, "not_found", "未找到可调用的当前定义")
	}
	return h.resolvePlan(ctx, p, out)
}

func (h *handler) draftPlan(ctx context.Context, p c.Principal, id, etag string) (plan, error) {
	var out plan
	reader, ok := h.cfg.Metadata.(DraftMetadataReader)
	if !ok {
		return out, problem(503, "draft_unavailable", "定义服务尚不支持草稿读取")
	}
	draft, err := reader.Draft(ctx, p.TenantID, id)
	if err != nil {
		return out, err
	}
	out.root = draft.Definition
	if draft.Status != "draft" || out.root.ID != id || out.root.TenantID != p.TenantID {
		return out, problem(404, "not_found", "未找到可试运行的草稿")
	}
	if err := h.authorizeOperation(ctx, p, "definition.edit", out.root.Kind, id); err != nil {
		return out, err
	}
	if err := h.authorize(ctx, p, out.root.Kind, id); err != nil {
		return out, err
	}
	if draft.ETag != etag {
		return out, problem(409, "draft_changed", "草稿已改变，请重新保存或载入后使用新的请求标识试运行")
	}
	if callable := definitionCallable(out.root); callable != nil && callable.SideEffects == "dataWrite" {
		return out, problem(422, "draft_writes_unsupported", "带数据写入的草稿不能试运行，请生效后正式调用")
	}
	return h.resolvePlan(ctx, p, out)
}

func (h *handler) resolvePlan(ctx context.Context, p c.Principal, out plan) (plan, error) {
	if err := c.ValidateActionRecordRead(out.root); err != nil {
		return out, problem(422, "invalid_record_read", err.Error())
	}
	if err := h.authorize(ctx, p, out.root.Kind, out.root.ID); err != nil {
		return out, err
	}
	var enumErr error
	out.root, enumErr = h.resolveCallableEnums(ctx, p, out.root)
	if enumErr != nil {
		return out, enumErr
	}
	if out.root.Kind == c.KindAction {
		if out.root.Action == nil || !supportedSideEffects(out.root.Action) || out.root.Action.ArtifactRef != "" {
			return out, problem(422, "unsupported_action", "仅执行纯计算或声明数据写入范围的源码Action")
		}
		if out.root.Action.Runtime != nil {
			out.implementation = out.root
			return out, executable(out.implementation)
		}
		if out.root.Action.FunctionID == "" {
			return out, problem(422, "runtime_missing", "此Action尚未配置源码或绑定Function")
		}
		fn, err := h.cfg.Metadata.Current(ctx, p.TenantID, out.root.Action.FunctionID)
		if err != nil {
			return out, err
		}
		out.implementation = fn.Definition
		if fn.Status != "active" || out.implementation.Kind != c.KindFunction || out.implementation.Function == nil || out.implementation.TenantID != p.TenantID || out.implementation.ID != out.root.Action.FunctionID {
			return out, problem(422, "invalid_function", "动作实现必须是同租户已生效Function")
		}
		if err := h.authorize(ctx, p, c.KindFunction, out.implementation.ID); err != nil {
			return out, err
		}
		if err := c.ValidateActionRecordRead(out.implementation); err != nil {
			return out, problem(422, "invalid_record_read", err.Error())
		}
		if !c.BoundRecordReadsEqual(out.root.Action, out.implementation.Function) {
			return out, problem(422, "record_read_mismatch", "动作和实现函数的当前记录读取声明不一致")
		}
		out.implementation, err = h.resolveCallableEnums(ctx, p, out.implementation)
		if err != nil {
			return out, err
		}
		if !sameSignature(out.root.Action.Input, out.implementation.Function.Input) || !sameSignature(out.root.Action.Output, out.implementation.Function.Output) {
			return out, problem(422, "signature_mismatch", "动作与实现函数的输入输出声明不一致")
		}
		if out.root.Action.SideEffects != out.implementation.Function.SideEffects || !sameDataWrite(out.root.Action.DataWrite, out.implementation.Function.DataWrite) {
			return out, problem(422, "data_scope_mismatch", "Action与Function的数据写入范围必须一致")
		}
	} else {
		if out.root.Function != nil && out.root.Function.RecordRead != nil {
			return out, problem(422, "action_context_required", "此函数需要由声明相同记录读取范围的动作调用")
		}
		out.implementation = out.root
	}
	if err := executable(out.implementation); err != nil {
		return out, err
	}
	return out, nil
}

func executable(definition c.Definition) error {
	callable := definitionCallable(definition)
	if callable == nil || callable.Runtime == nil {
		return problem(422, "runtime_missing", "此定义尚未配置源码实现")
	}
	runtime := callable.Runtime
	if !supportedSideEffects(callable) || callable.FunctionID != "" || callable.ArtifactRef != "" || definition.Kind == c.KindFunction && len(callable.TargetSchemaIDs) > 0 {
		return problem(422, "unsupported_runtime", "仅支持纯计算或声明数据写入范围的内联源码")
	}
	if c.ValidateScriptRuntime(runtime) != nil {
		return problem(422, "unsupported_runtime", "源码语言、内容、入口或运行时限无效")
	}
	if err := validateParameters(callable.Input); err != nil {
		return err
	}
	return validateParameters(callable.Output)
}

func (h *handler) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	if h.cfg.Store == nil || h.cfg.Store.Ping(ctx) != nil || h.cfg.Runner == nil {
		writeProblem(w, problem(503, "not_ready", "执行存储或运行器尚未就绪"))
		return
	}
	if len(availableRuntimes(ctx, h.cfg.Runner)) == 0 {
		writeProblem(w, problem(503, "runtime_unavailable", "运行器尚未就绪"))
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

func (h *handler) capabilities(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	runtimes := []string{}
	if h.cfg.Runner != nil && h.cfg.Store != nil && h.cfg.Store.Ping(ctx) == nil {
		runtimes = availableRuntimes(ctx, h.cfg.Runner)
	}
	available := len(runtimes) > 0
	sourceTools := []string{}
	if _, ok := h.cfg.Runner.(sourceToolRunner); ok {
		for _, language := range runtimes {
			if language == "go" {
				sourceTools = append(sourceTools, language)
			}
		}
	}
	out := map[string]any{"invocation": available, "draftInvocation": available, "sourceDiagnostics": true, "testCases": true, "runtimes": runtimes, "supportedRuntimes": supportedRuntimes, "sourceTools": sourceTools, "synchronous": true, "async": h.jobs != nil && available, "sideEffects": []string{"none"}, "maxTimeoutSeconds": 30, "maxConcurrent": cap(h.slots), "maxPayloadBytes": MaxPayloadBytes, "actionInlineSource": true, "actionRequiresFunctionInvoke": true}
	if _, ok := h.cfg.Store.(*SQLStore); ok && h.jobs != nil {
		out["scheduleModes"] = []string{"interval", "daily", "weekly", "cron"}
		out["maxScheduleDelegationDays"] = maxScheduleDelegationDays
		out["scheduleBacklogPolicies"] = []string{"coalesce", "skip_missed", "catch_up"}
	}
	if _, ok := h.cfg.Runner.(DataRunner); ok && dataTransactionsConfigured(h.cfg.DataTransactions) {
		if _, durable := h.cfg.Store.(PreparingStore); durable && available {
			out["sideEffects"] = []string{"none", "dataWrite"}
			out["dataWriteTransactions"] = true
			out["asyncWriteActions"] = h.asyncWritesReady()
			out["asyncLinkWriteActions"] = h.asyncWritesReady()
			out["dataWriteDraftInvocation"] = false
			out["maxTransactionItems"] = c.MaxBulkWriteItems
		}
	}
	if _, ok := h.cfg.DataTransactions.(actionRecordClient); ok && available && dataTransactionsConfigured(h.cfg.DataTransactions) {
		out["actionRecordRead"] = true
		out["boundActionRecordRead"] = true
		out["asyncActionRecordRead"] = h.jobs != nil
		out["asyncActionRecordWrite"] = h.asyncWritesReady()
	}
	if !available {
		out["reason"] = "运行器或执行存储尚未就绪"
	}
	writeJSON(w, 200, out)
	return nil
}

func decodeRequest(w http.ResponseWriter, r *http.Request, out any) error {
	r.Body = http.MaxBytesReader(w, r.Body, MaxPayloadBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return problem(413, "request_budget", "调用请求超过256KiB预算")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(out) != nil || decoder.Decode(new(any)) != io.EOF {
		return problem(400, "invalid_json", "请求须为已声明结构的单个JSON对象")
	}
	return nil
}

func (h *handler) invoke(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	if h.cfg.Store == nil || h.cfg.Runner == nil {
		return problem(503, "execution_unavailable", "执行服务未完整配置")
	}
	key := r.Header.Get("Idempotency-Key")
	if !requestKeyPattern.MatchString(key) || strings.HasPrefix(key, "schedule:") {
		return problem(400, "idempotency_required", "须提供1至128字符的Idempotency-Key请求标识")
	}
	var request c.InvocationRequest
	if err := decodeRequest(w, r, &request); err != nil {
		return err
	}
	if !validID(request.DefinitionID) {
		return problem(400, "invalid_definition", "定义标识无效")
	}
	if request.DraftETag != "" && !draftETagPattern.MatchString(request.DraftETag) {
		return problem(400, "invalid_draft_etag", "草稿并发凭证须为已保存草稿的ETag")
	}
	if request.DraftETag != "" && platform.ValidAccessToken(platform.Bearer(r)) {
		return problem(403, "connection_scope_denied", "外部连接仅允许调用当前生效定义，不允许草稿试运行")
	}
	if request.Async && request.DraftETag != "" {
		return problem(422, "unsupported_async", "草稿不能提交持久任务")
	}
	if request.Async && platform.ValidAccessToken(platform.Bearer(r)) {
		return problem(403, "connection_scope_denied", "持久任务仅支持浏览器会话")
	}
	hash := digest(request)
	previous, err := h.cfg.Store.FindKey(r.Context(), p.TenantID, p.Subject, key)
	if err == nil {
		return h.replay(w, r, p, previous, hash)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !request.Async {
		select {
		case h.slots <- struct{}{}:
			defer func() { <-h.slots }()
		default:
			return problem(429, "execution_busy", "计算并发已满，请稍后使用原请求标识重试")
		}
	}
	mode := c.InvocationModeCurrent
	var initial plan
	if request.DraftETag != "" {
		mode = c.InvocationModeDraft
		initial, err = h.draftPlan(r.Context(), p, request.DefinitionID, request.DraftETag)
	} else {
		initial, err = h.plan(r.Context(), p, request.DefinitionID)
	}
	if err != nil {
		return err
	}
	rootCallable := definitionCallable(initial.root)
	if request.Async {
		input, err := buildInput(rootCallable.Input, request.Input)
		if err != nil {
			return err
		}
		return h.enqueueJob(w, r, p, key, hash, initial, input)
	}
	if rootCallable.RecordRead != nil && (mode != c.InvocationModeCurrent || platform.ValidAccessToken(platform.Bearer(r))) {
		return problem(403, "record_read_unsupported", "当前记录读取仅支持浏览器调用当前定义")
	}
	if rootCallable.SideEffects == "dataWrite" {
		if platform.ValidAccessToken(platform.Bearer(r)) {
			return problem(403, "connection_scope_denied", "外部连接不允许调用带数据写入的定义")
		}
		if _, ok := h.cfg.Runner.(DataRunner); !ok || !dataTransactionsConfigured(h.cfg.DataTransactions) {
			return problem(503, "data_transactions_unavailable", "运行器或数据事务服务尚未配置")
		}
		if _, ok := h.cfg.Store.(PreparingStore); !ok {
			return problem(503, "data_transactions_unavailable", "执行存储尚不支持事务恢复")
		}
	}
	runtime := definitionCallable(initial.implementation).Runtime
	namedInput, err := buildInput(rootCallable.Input, request.Input)
	if err != nil {
		return err
	}
	readyCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	imageID, err := readyRuntime(readyCtx, h.cfg.Runner, runtime.Language)
	cancel()
	if err != nil {
		return problem(503, "runtime_unavailable", runtimeLabel(runtime.Language)+"运行器尚未就绪")
	}
	now := time.Now().UTC()
	record := Record{TenantID: p.TenantID, SubjectID: p.Subject, RequestKey: key, RequestHash: hash, Root: initial.root, Implementation: initial.implementation, Input: namedInput, ImageID: imageID, DeadlineAt: now.Add(time.Duration(runtime.TimeoutSeconds)*time.Second + 90*time.Second), Invocation: c.Invocation{ID: c.NewID(), DefinitionID: initial.root.ID, DefinitionName: initial.root.Name, Kind: initial.root.Kind, Status: "running", CreatedAt: now.Format(time.RFC3339Nano), CodeDigest: sourceDigest(runtime.Source), Mode: mode, DraftETag: request.DraftETag}}
	runnerInput := namedInput
	if rootCallable.RecordRead != nil {
		snapshot, err := h.actionRecordSnapshot(r.Context(), r, record)
		if err != nil {
			return err
		}
		record.RecordReadDigest = actionRecordDigest(snapshot)
		if rootCallable.SideEffects == "dataWrite" {
			record.RecordReadETag = snapshot.ETag
			record.RecordReadAuthorization = snapshot.Authorization
		}
		runnerInput, err = withActionRecord(namedInput, snapshot)
		if err != nil {
			return err
		}
	}
	// Recheck after setup and immediately before admission; no saved allow or
	// user-supplied viaAction context can substitute for these current checks.
	if err := h.checkRecord(r.Context(), r, p, record); err != nil {
		return err
	}
	claimed, err := h.cfg.Store.Claim(r.Context(), record)
	if err != nil {
		return err
	}
	if !claimed {
		other, err := h.cfg.Store.FindKey(r.Context(), p.TenantID, p.Subject, key)
		if err != nil {
			return err
		}
		return h.replay(w, r, p, other, hash)
	}
	w.Header().Set("Location", "/execution/invocations/"+record.Invocation.ID)
	// A definition or session can change after claiming. Such a record becomes
	// a failed invocation; it is never silently abandoned or automatically run.
	admissionContext := r.Context()
	if rootCallable.SideEffects == "dataWrite" || mode == c.InvocationModeDraft {
		admissionContext = context.WithValue(admissionContext, callableAdmissionKey{}, true)
	}
	if err := h.checkRecord(admissionContext, r, p, record); err != nil {
		record.Invocation.Status = "failed"
		record.Invocation.Error = &c.Error{Code: "authorization_changed", Message: "启动前当前身份、授权或定义已改变"}
		return h.finish(w, r, p, record, 201)
	}
	runCtx, stop := context.WithTimeout(r.Context(), time.Duration(runtime.TimeoutSeconds)*time.Second)
	var output map[string]json.RawMessage
	var executionPlan c.ScriptExecutionResult
	var runErr error
	if rootCallable.SideEffects == "dataWrite" {
		var execution c.ScriptExecutionResult
		execution, runErr = h.cfg.Runner.(DataRunner).RunWithData(runCtx, runtime, runnerInput, imageID)
		output, executionPlan = execution.Output, execution
	} else {
		output, runErr = h.cfg.Runner.Run(runCtx, runtime, runnerInput, imageID)
	}
	stop()
	if runErr != nil {
		var re *RunError
		if errors.As(runErr, &re) {
			record.Invocation.Status = re.Status
			record.Invocation.Error = &c.Error{Code: re.Code, Message: re.Message}
			var diagnosticError *DiagnosticRunError
			if errors.As(runErr, &diagnosticError) {
				record.Invocation.Diagnostics = diagnosticError.Diagnostics
			}
		} else {
			record.Invocation.Status = "failed"
			record.Invocation.Error = &c.Error{Code: "runtime_failed", Message: runtimeLabel(runtime.Language) + "执行失败"}
		}
	} else {
		values, e := buildOutput(rootCallable.Output, output)
		if e != nil {
			record.Invocation.Status = "failed"
			record.Invocation.Error = &c.Error{Code: "invalid_output", Message: "函数输出未通过声明校验"}
		} else {
			record.Invocation.Status = "succeeded"
			record.Invocation.Output = values
			if rootCallable.SideEffects == "dataWrite" && len(executionPlan.Operations)+len(executionPlan.Links)+len(executionPlan.LinkDeletes) > 0 {
				return h.prepareDataTransaction(w, r, p, record, executionPlan)
			}
		}
	}
	return h.finish(w, r, p, record, 201)
}

func (h *handler) finish(w http.ResponseWriter, r *http.Request, p c.Principal, record Record, status int) error {
	record.Invocation.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	// A disconnected browser must not prevent recording a terminal outcome.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	saved, err := h.cfg.Store.Finish(ctx, record)
	cancel()
	if err != nil {
		return err
	}
	if !saved {
		record, err = h.cfg.Store.FindID(r.Context(), p.TenantID, p.Subject, record.Invocation.ID)
		if err != nil {
			return err
		}
	}
	if err := h.checkRecord(r.Context(), r, p, record); err != nil {
		return err
	}
	writeJSON(w, status, record.Invocation)
	return nil
}

func (h *handler) checkRecord(ctx context.Context, r *http.Request, p c.Principal, record Record) error {
	if record.TenantID != p.TenantID || record.SubjectID != p.Subject {
		return sql.ErrNoRows
	}
	if callable := definitionCallable(record.Root); callable != nil && callable.SideEffects == "dataWrite" && platform.ValidAccessToken(platform.Bearer(r)) {
		return problem(403, "connection_scope_denied", "外部连接不允许调用或读取数据写入执行")
	}
	if err := h.session(ctx, r, p); err != nil {
		return err
	}
	if record.Job != nil {
		if _, err := h.jobPrincipal(ctx, record); err != nil {
			return err
		}
	}
	var current plan
	var err error
	if record.Invocation.Mode == c.InvocationModeDraft {
		if platform.ValidAccessToken(platform.Bearer(r)) {
			return problem(403, "connection_scope_denied", "外部连接不允许读取草稿执行结果")
		}
		if !draftETagPattern.MatchString(record.Invocation.DraftETag) {
			return problem(409, "invalid_record", "草稿执行记录的并发凭证无效")
		}
		current, err = h.draftPlan(ctx, p, record.Root.ID, record.Invocation.DraftETag)
	} else if record.Invocation.Mode == "" || record.Invocation.Mode == c.InvocationModeCurrent {
		current, err = h.plan(ctx, p, record.Root.ID)
	} else {
		return problem(409, "invalid_record", "执行记录的实现模式无效")
	}
	if err != nil {
		return err
	}
	if digest(current.root) != digest(record.Root) || digest(current.implementation) != digest(record.Implementation) {
		if record.Transaction != nil {
			return problem(409, "definition_changed", "当前定义已改变，原事务结果须先核对；请勿更换请求标识重复执行写入")
		}
		return problem(409, "definition_changed", "当前定义已改变，无法按原执行上下文安全交付结果；请使用新请求标识重新运行")
	}
	if record.Root.Action != nil && record.Root.Action.RecordRead != nil {
		snapshot, err := h.actionRecordSnapshot(ctx, r, record)
		if err != nil {
			return err
		}
		if record.Transaction == nil && (record.RecordReadDigest == "" || actionRecordDigest(snapshot) != record.RecordReadDigest) {
			return problem(409, "record_changed", "当前记录已改变，请重新调用")
		}
	}
	return nil
}

func (h *handler) replay(w http.ResponseWriter, r *http.Request, p c.Principal, record Record, hash string) error {
	if record.RequestHash != hash {
		return problem(409, "idempotency_conflict", "此请求标识已用于不同的定义或参数")
	}
	return h.deliver(w, r, p, record)
}

func (h *handler) get(w http.ResponseWriter, r *http.Request, p c.Principal) error {
	if h.cfg.Store == nil {
		return problem(503, "execution_unavailable", "执行存储未配置")
	}
	if !validID(r.PathValue("id")) {
		return problem(404, "not_found", "未找到当前账号的执行记录")
	}
	record, err := h.cfg.Store.FindID(r.Context(), p.TenantID, p.Subject, r.PathValue("id"))
	if err != nil {
		return err
	}
	return h.deliver(w, r, p, record)
}

const interruptedMessage = "执行未在约定期限内完成，结果需重新发起计算核对"

func (h *handler) deliver(w http.ResponseWriter, r *http.Request, p c.Principal, record Record) error {
	if record.Job != nil {
		return h.deliverJob(w, r, p, record)
	}
	if err := h.checkRecord(r.Context(), r, p, record); err != nil {
		return err
	}
	if record.Invocation.Status == "committing" {
		return h.resolveDataTransaction(w, r, p, record, r.Method != http.MethodPost, 200)
	}
	if record.Invocation.Status == "running" && time.Now().After(record.DeadlineAt) {
		record.Invocation.Status = "interrupted"
		record.Invocation.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
		record.Invocation.Error = &c.Error{Code: "execution_interrupted", Message: interruptedMessage}
		saved, err := h.cfg.Store.Finish(r.Context(), record)
		if err != nil {
			return err
		}
		if !saved {
			record, err = h.cfg.Store.FindID(r.Context(), p.TenantID, p.Subject, record.Invocation.ID)
			if err != nil {
				return err
			}
		}
		if err := h.checkRecord(r.Context(), r, p, record); err != nil {
			return err
		}
		if record.Invocation.Status == "committing" {
			return h.resolveDataTransaction(w, r, p, record, r.Method != http.MethodPost, 200)
		}
	}
	status := 200
	if record.Invocation.Status == "running" {
		status = 202
	}
	if record.Invocation.Mode == "" {
		// Older persisted records predate the draft protocol and always invoked
		// the active definition. Preserve their wire identity on delivery.
		record.Invocation.Mode = c.InvocationModeCurrent
	}
	w.Header().Set("Location", "/execution/invocations/"+record.Invocation.ID)
	writeJSON(w, status, record.Invocation)
	return nil
}
