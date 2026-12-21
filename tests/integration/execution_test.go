package integration_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
	execution "github.com/wuhy80/AgentForge-Ontology/services/execution"
	metadata "github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

const executionOrigin = "https://127.0.0.1:5173"

type executionHTTP struct {
	t       *testing.T
	cookies []*http.Cookie
	csrf    string
	client  *http.Client
}

func (h *executionHTTP) request(method, endpoint string, body any, headers map[string]string, want int, out any) http.Header {
	h.t.Helper()
	header, _ := h.requestStatus(method, endpoint, body, headers, out, want)
	return header
}

func (h *executionHTTP) requestStatus(method, endpoint string, body any, headers map[string]string, out any, want ...int) (http.Header, int) {
	h.t.Helper()
	header, status, err := h.doRequest(context.Background(), method, endpoint, body, headers, out, want...)
	if err != nil {
		h.t.Fatal(err)
	}
	return header, status
}

// The caller is responsible for reporting the error on the test goroutine.
// Do not copy the response body or user credentials into diagnostics.
func (h *executionHTTP) doRequest(ctx context.Context, method, endpoint string, body any, headers map[string]string, out any, want ...int) (http.Header, int, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(encoded)
	}
	r, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, 0, err
	}
	r.Host = "127.0.0.1:5173"
	r.Header.Set("Origin", executionOrigin)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CSRF-Token", h.csrf)
	for _, cookie := range h.cookies {
		r.AddCookie(cookie)
	}
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	client := h.client
	if client == nil {
		client = &http.Client{Timeout: 45 * time.Second}
	}
	res, err := client.Do(r)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	encoded, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, 0, err
	}
	if !slices.Contains(want, res.StatusCode) {
		return nil, res.StatusCode, fmt.Errorf("%s: got %d want %v", method, res.StatusCode, want)
	}
	if out != nil && json.Unmarshal(encoded, out) != nil {
		return nil, res.StatusCode, fmt.Errorf("invalid response with status %d", res.StatusCode)
	}
	return res.Header, res.StatusCode, nil
}

func executionInternal(service string, action func(http.ResponseWriter, *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !platform.EqualSecret(platform.Bearer(r), service) {
			platform.WriteError(w, 401, "service_unauthenticated", "需要服务身份")
			return
		}
		action(w, r)
	})
}

func executionLengthFunction() c.Definition {
	return c.Definition{Kind: c.KindFunction, Name: "计算字符数", Function: &c.Callable{
		Input: []c.Property{{Name: "正文", DataType: "string", Required: true}}, Output: []c.Property{{Name: "字符数", DataType: "int64", Required: true}}, SideEffects: "none",
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    print('private diagnostic must not escape')\n    return {'字符数': str(len(inputs['正文']))}\n"},
	}}
}

func publishExecutionDefinition(admin *executionHTTP, metaURL, category, group string, def c.Definition) c.CurrentDefinition {
	admin.t.Helper()
	def.CategoryID, def.GroupID = category, group
	var draft, current c.CurrentDefinition
	path := metaURL + "/metadata/definitions"
	headers := admin.request("POST", path, def, nil, 201, &draft)
	path += "/" + draft.Definition.ID
	admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	admin.request("GET", path, nil, nil, 200, &current)
	return current
}

// Uses the real account store, current OPA policy, public cookie/CSRF routes,
// three independent databases and actual restricted language containers.
func TestCallableExecutionSessionsAndOPAEndToEnd(t *testing.T) {
	verifyCallableExecution(t, "mysql", os.Getenv("ONTOLOGY_TEST_EXECUTION_DSN"))
}

func TestPostgreSQLCallableExecutionSessionsAndOPAEndToEnd(t *testing.T) {
	verifyCallableExecution(t, "postgresql", os.Getenv("ONTOLOGY_TEST_EXECUTION_POSTGRES_DSN"))
}

func verifyCallableExecution(t *testing.T, driver, edsn string) {
	mdsn, ddsn := os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN")
	opaURL := os.Getenv("ONTOLOGY_TEST_OPA_URL")
	if mdsn == "" || ddsn == "" || edsn == "" || opaURL == "" || os.Getenv("EXECUTION_TEST_DOCKER") != "1" {
		t.Skip("set three ONTOLOGY_TEST_*_DSN values, ONTOLOGY_TEST_OPA_URL and EXECUTION_TEST_DOCKER=1 for real callable/session/OPA integration")
	}
	suiteTimeout := 5 * time.Minute
	if os.Getenv("ONTOLOGY_TEST_WORKER_MULTI_TENANT") == "1" {
		suiteTimeout += multiTenantOfferDuration
	}
	soakBudget, soakErr := executionSoakBudget()
	if soakErr != nil {
		t.Fatal(soakErr)
	}
	suiteTimeout += soakBudget
	ctx, cancel := context.WithTimeout(context.Background(), suiteTimeout)
	defer cancel()
	open := func(dsn string) *storage.Engine {
		e, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn, MaxOpen: 6, MaxIdle: 2})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.Close() })
		return e
	}
	me, de := open(mdsn), open(ddsn)
	ee, err := execution.OpenDatabase(ctx, storage.Config{Driver: driver, DSN: edsn, MaxOpen: 6, MaxIdle: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ee.Close() })
	if err := execution.MigrateDatabase(ctx, ee); err != nil {
		t.Fatal(err)
	}
	for _, set := range []struct {
		engine     *storage.Engine
		name       string
		migrations []storage.Migration
	}{
		{me, "metadata", append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)},
		{de, "data", data.Migrations},
	} {
		if err := storage.Migrate(ctx, set.engine.DB(), set.name, set.migrations); err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("ONTOLOGY_TEST_WORKER_SOAK") == "1" {
		var existingRecords int
		if ee.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM af_execution_invocations").Scan(&existingRecords) != nil || existingRecords != 0 {
			t.Fatal("soak requires an initially empty, exclusive execution queue")
		}
	}
	tenant, otherTenant := "python-e2e-"+c.NewID(), "python-other-"+c.NewID()
	t.Cleanup(func() {
		for _, tenantID := range []string{tenant, otherTenant} {
			if _, err := ee.DB().Exec(executionFixtureSQL(ee.DB(), "DELETE FROM af_execution_schedules WHERE tenant_id=?"), tenantID); err != nil {
				t.Error(err)
			}
			if _, err := ee.DB().Exec(executionFixtureSQL(ee.DB(), "DELETE FROM af_execution_invocations WHERE tenant_id=?"), tenantID); err != nil {
				t.Error(err)
			}
			if _, err := ee.DB().Exec(executionFixtureSQL(ee.DB(), "DELETE FROM af_execution_job_admissions WHERE tenant_id=?"), tenantID); err != nil {
				t.Error(err)
			}
			cleanupOntologyTenant(t, me, de, tenantID)
			for _, table := range []string{"af_data_record_lifecycle_runs", "af_data_record_lifecycles"} {
				if _, err := de.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", tenantID); err != nil {
					t.Error(err)
				}
			}
			for _, table := range []string{"af_identity_user_group_members", "af_identity_user_groups", "af_identity_sessions", "af_identity_audit", "af_identity_users", "af_identity_roles", "af_identity_tenants"} {
				if _, err := me.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", tenantID); err != nil {
					t.Error(err)
				}
			}
		}
	})
	opa := &platform.OPAAuthorizer{URL: opaURL}
	accounts := identity.NewStore(me.DB(), opa, executionOrigin)
	const password = "integration-python-password-123"
	for _, tenantID := range []string{tenant, otherTenant} {
		if err := accounts.Bootstrap(ctx, tenantID, "admin", password); err != nil {
			t.Fatal(err)
		}
	}
	metaMux := http.NewServeMux()
	metaServer := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, true, accounts, metaMux))
	defer metaServer.Close()
	execMux := http.NewServeMux()
	execServer := httptest.NewTLSServer(execMux)
	defer execServer.Close()
	dataConfig := data.Config{ExecutionURL: execServer.URL, Engine: de, Authorizer: accounts, SessionChecker: accounts,
		MetadataURL: metaServer.URL, ServiceToken: serviceToken, CursorSecret: cursorSecret, HTTPClient: metaServer.Client()}
	dataServer := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, false, accounts, data.NewHandler(dataConfig)))
	defer dataServer.Close()
	metaMux.Handle("/metadata/auth/", accounts.NewHandler())
	metaMux.Handle("/metadata/admin/", accounts.NewHandler())
	var jobIdentityUnavailable atomic.Bool
	metaMux.Handle("POST /internal/identity/session", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var check c.SessionCheck
		if json.NewDecoder(r.Body).Decode(&check) != nil {
			platform.WriteError(w, 400, "invalid_json", "无效请求")
			return
		}
		if check.SessionFingerprint != "" && jobIdentityUnavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		result, err := accounts.CheckSession(r.Context(), check)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	}))
	metaMux.Handle("POST /internal/authorization/decision", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var check c.AuthorizationCheck
		if json.NewDecoder(r.Body).Decode(&check) != nil {
			platform.WriteError(w, 400, "invalid_json", "无效请求")
			return
		}
		result, err := accounts.Authorize(r.Context(), check.Principal, check.Request)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	}))
	roots := x509.NewCertPool()
	roots.AddCert(metaServer.Certificate())
	roots.AddCert(dataServer.Certificate())
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	browserClient := &http.Client{Transport: transport, Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	metaMux.Handle("/", metadata.NewHandler(metadata.Config{Engine: me, Authorizer: accounts, CallablePolicyReferences: accounts, SessionChecker: accounts,
		DataURL: dataServer.URL, ExecutionURL: execServer.URL, ServiceToken: serviceToken, HTTPClient: browserClient}))
	login := func(tenantID, username string) (*executionHTTP, c.Session) {
		h := &executionHTTP{t: t, client: browserClient}
		var session c.Session
		headers := h.request("POST", metaServer.URL+"/metadata/auth/login", c.LoginRequest{Tenant: tenantID, Username: username, Password: password}, nil, 200, &session)
		response := http.Response{Header: headers}
		h.cookies, h.csrf = response.Cookies(), session.CSRFToken
		return h, session
	}
	admin, session := login(tenant, "admin")
	other, _ := login(otherTenant, "admin")
	checker := &platform.RemoteSessionChecker{URL: metaServer.URL, ServiceToken: serviceToken, Client: metaServer.Client()}
	image := os.Getenv("ONTOLOGY_PYTHON_IMAGE")
	if image == "" {
		image = "python:3.12-alpine"
	}
	runner := &execution.DockerRunner{Isolation: "trusted", Image: image, JavaScriptImage: os.Getenv("ONTOLOGY_JAVASCRIPT_IMAGE"), GoImage: os.Getenv("ONTOLOGY_GO_IMAGE"), Binary: os.Getenv("ONTOLOGY_DOCKER_BINARY")}
	if _, err := runner.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	workerContext, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	execConfig := execution.Config{WorkerContext: workerContext, ServiceToken: serviceToken, Store: execution.NewSQLStore(ee), Authorizer: &platform.RemoteAuthorizer{URL: metaServer.URL, ServiceToken: serviceToken, Client: metaServer.Client()}, SessionChecker: checker, Metadata: &execution.RemoteMetadata{URL: metaServer.URL, ServiceToken: serviceToken, Client: metaServer.Client()}, Runner: runner, DataTransactions: &execution.RemoteDataTransactions{URL: dataServer.URL, ServiceToken: serviceToken, Client: dataServer.Client()}}
	execApp := execution.NewHandler(execConfig)
	execReplica := execution.NewHandler(execConfig)
	execConfig.WorkerContext = nil
	var dropFirstLifecycleReceipt atomic.Bool
	var pauseLifecycleDelivery atomic.Bool
	protectedExecution := platform.ProtectSessionRoutes(serviceToken, false, checker, execApp)
	protectedReplica := platform.ProtectSessionRoutes(serviceToken, false, checker, execReplica)
	var lifecycleRequests atomic.Uint64
	execMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		target := protectedExecution
		if r.URL.Path == "/internal/lifecycle-computations" && lifecycleRequests.Add(1)%2 == 0 {
			target = protectedReplica
		}
		if r.URL.Path == "/internal/lifecycle-computations" && pauseLifecycleDelivery.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/internal/lifecycle-computations" && dropFirstLifecycleReceipt.CompareAndSwap(true, false) {
			target.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		target.ServeHTTP(w, r)
	})
	roots.AddCert(execServer.Certificate())
	var category, group c.Organization
	admin.request("POST", metaServer.URL+"/metadata/categories", map[string]string{"name": "Python执行验收"}, nil, 201, &category)
	admin.request("POST", metaServer.URL+"/metadata/groups", map[string]string{"name": "计算", "categoryId": category.ID}, nil, 201, &group)
	publish := func(def c.Definition) c.CurrentDefinition {
		return publishExecutionDefinition(admin, metaServer.URL, category.ID, group.ID, def)
	}
	fn := publish(executionLengthFunction())
	action := publish(c.Definition{Kind: c.KindAction, Name: "统计笔记", Action: &c.Callable{FunctionID: fn.Definition.ID, SideEffects: "none", Input: []c.Property{{Name: "正文", DataType: "string", Required: true}}, Output: []c.Property{{Name: "字符数", DataType: "int64", Required: true}}}})
	inline := publish(c.Definition{Kind: c.KindAction, Name: "独立源码统计笔记", Action: &c.Callable{
		Input: []c.Property{{Name: "正文", DataType: "string", Required: true}}, Output: []c.Property{{Name: "字符数", DataType: "int64", Required: true}}, SideEffects: "none",
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    return {'字符数': str(len(inputs['正文']) + 10)}\n"},
	}})
	if fn.Definition.Function.Input[0].ID == action.Definition.Action.Input[0].ID {
		t.Fatal("independent signatures must keep their own parameter identity")
	}
	// Explicitly grant this fixture's role; existing tenants are never upgraded.
	var policy c.PolicyRecord
	admin.request("GET", metaServer.URL+"/metadata/admin/policy", nil, nil, 200, &policy)
	roleID := session.User.RoleIDs[0]
	for _, op := range []string{"function.invoke", "action.invoke"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "allow", Operation: op, ResourceID: "*"})
	}
	savePolicy := func(rules []c.PermissionRule) {
		var latest c.PolicyRecord
		admin.request("GET", metaServer.URL+"/metadata/admin/policy", nil, nil, 200, &latest)
		headers := admin.request("PUT", metaServer.URL+"/metadata/admin/policy", c.PermissionPolicy{Rules: rules}, map[string]string{"If-Match": `"` + latest.ETag + `"`}, 200, nil)
		admin.request("POST", metaServer.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	}
	savePolicy(policy.Current.Rules)
	var lifecycleInvocationID string
	t.Run("CallableFieldMigration", func(t *testing.T) {
		verifyCallableFieldMigration(t, admin, other, metaServer.URL, dataServer.URL, execServer.URL, publish)
	})
	t.Run("ScheduleLifecycle", func(t *testing.T) {
		browser := *admin
		browser.t = t
		for _, kind := range []c.Kind{c.KindFunction, c.KindAction} {
			def := c.Definition{Kind: kind, Name: "周期依赖" + string(kind)}
			body := &c.Callable{SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    return {}\n"}}
			if kind == c.KindFunction {
				def.Function = body
			} else {
				def.Action = body
			}
			current := publish(def)
			path := metaServer.URL + "/metadata/definitions/" + current.Definition.ID
			match := map[string]string{"If-Match": `"` + current.ETag + `"`}
			browser.request("GET", path+"/disable-preview", nil, match, 200, nil)
			schedules := execServer.URL + "/execution/schedules"
			var rule c.ScheduleSummary
			interval := int64(300)
			input := c.ScheduleRequest{DefinitionID: current.Definition.ID, ScheduleTiming: c.ScheduleTiming{EverySeconds: &interval}}
			browser.request("POST", schedules, input, nil, 201, &rule)
			for _, op := range []struct{ method, route string }{{"GET", "/disable-preview"}, {"POST", "/disable"}} {
				var blocked c.Error
				browser.request(op.method, path+op.route, nil, match, 409, &blocked)
				if blocked.Code != "definition_schedule_in_use" || strings.Contains(blocked.Message, rule.ID) {
					t.Fatalf("unexpected schedule impact: %+v", blocked)
				}
			}
			if kind == c.KindAction {
				// Only the isolated fixture is damaged. Management and recovery
				// must remain available through ordinary session routes.
				if _, err := ee.DB().ExecContext(ctx, executionFixtureSQL(ee.DB(), "UPDATE af_execution_schedules SET schedule_json='{' WHERE tenant_id=? AND id=?"), tenant, rule.ID); err != nil {
					t.Fatal(err)
				}
				var healthy c.ScheduleSummary
				browser.request("POST", schedules, input, nil, 201, &healthy)
				var page struct{ Data []c.ScheduleSummary }
				browser.request("GET", schedules, nil, nil, 200, &page)
				if len(page.Data) != 2 || !slices.ContainsFunc(page.Data, func(row c.ScheduleSummary) bool { return row.ID == rule.ID && row.Invalid }) ||
					!slices.ContainsFunc(page.Data, func(row c.ScheduleSummary) bool {
						return row.ID == healthy.ID && !row.Invalid && row.DefinitionID == input.DefinitionID
					}) {
					t.Fatal("owner cannot distinguish damaged and valid rules")
				}
				other.request("GET", schedules, nil, nil, 200, &page)
				if len(page.Data) != 0 {
					t.Fatal("damaged rule escaped tenant scope")
				}
				var unknown c.Error
				browser.request("GET", path+"/disable-preview", nil, match, 409, &unknown)
				if unknown.Code != "definition_schedule_in_use" {
					t.Fatalf("known schedule no longer blocked its target: %s", unknown.Code)
				}
				browser.request("DELETE", schedules+"/"+healthy.ID, nil, nil, 204, nil)
				browser.request("POST", path+"/disable", nil, match, 503, &unknown)
				if unknown.Code != "execution_impact_unavailable" {
					t.Fatalf("unreadable rule target did not reject disable: %s", unknown.Code)
				}
			}
			browser.request("DELETE", schedules+"/"+rule.ID, nil, nil, 204, nil)
			browser.request("POST", path+"/disable", nil, match, 200, nil)
			browser.request("POST", schedules, input, nil, 404, nil)
			browser.request("GET", path+"/delete-preview", nil, match, 204, nil)
			browser.request("DELETE", path, nil, match, 204, nil)
		}
	})
	t.Run("LifecycleCompute", func(t *testing.T) {
		parent := admin.t
		admin.t = t
		defer func() { admin.t = parent }()
		compute := publish(c.Definition{Kind: c.KindFunction, Name: "阶段计算", Function: &c.Callable{
			Input:  []c.Property{{Name: "记录标题", DataType: "string", Required: true}},
			Output: []c.Property{{Name: "结果", DataType: "string", Required: true}}, SideEffects: "none",
			Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    raise ValueError('fixture')\n"},
		}})
		start, end, move, title := c.NewID(), c.NewID(), c.NewID(), c.NewID()
		schema := publish(c.Definition{Kind: c.KindSchema, Name: "计算流程", Schema: &c.Schema{
			Mode: "schema_2_db", Properties: []c.Property{{ID: title, Name: "标题", DataType: "string", Required: true}},
			Lifecycle: &c.SchemaLifecycle{InitialStageID: start,
				Stages:      []c.LifecycleStage{{ID: start, Name: "待办"}, {ID: end, Name: "完成", ComputeFunctionID: compute.Definition.ID, ComputeInputs: map[string]string{compute.Definition.Function.Input[0].ID: title}}},
				Transitions: []c.LifecycleTransition{{ID: move, Name: "完成办理", From: start, To: end}}},
		}})
		var record c.Instance
		path := dataServer.URL + "/data/schemas/" + schema.Definition.ID + "/instances"
		// Corrupt an older event in the isolated store before starting either
		// delivery worker. The next transition must still reach Execution.
		var damaged c.Instance
		admin.request("POST", path, c.WriteRequest{Values: map[string]json.RawMessage{title: raw("损坏事件夹具")},
			IdempotencyKey: c.NewID()}, nil, 201, &damaged)
		damagedPath := path + "/" + damaged.ID + "/lifecycle"
		admin.request("POST", damagedPath+"/transitions", map[string]string{"transitionId": move}, nil, 204, nil)
		var damagedView c.RecordLifecycle
		admin.request("GET", damagedPath, nil, nil, 200, &damagedView)
		if len(damagedView.History) != 1 {
			t.Fatal("missing transition for damaged event fixture")
		}
		damagedID := damagedView.History[0].ID
		if _, err := de.DB().ExecContext(ctx, "UPDATE af_data_outbox SET payload='{' WHERE tenant_id=? AND id=?", tenant, damagedID); err != nil {
			t.Fatal(err)
		}
		admin.request("POST", path, c.WriteRequest{Values: map[string]json.RawMessage{schema.Definition.Schema.Properties[0].ID: raw("验收")},
			IdempotencyKey: c.NewID()}, nil, 201, &record)
		path += "/" + record.ID + "/lifecycle"
		dropFirstLifecycleReceipt.Store(true)
		admin.request("POST", path+"/transitions", map[string]string{"transitionId": move}, nil, 204, nil)
		waitFor := func(status string) c.LifecycleRun {
			t.Helper()
			for deadline := time.Now().Add(30 * time.Second); ; {
				var view c.RecordLifecycle
				_, code := admin.requestStatus("GET", path, nil, nil, &view, 200, 429)
				if code == 429 && time.Now().Before(deadline) {
					time.Sleep(time.Second)
					continue
				}
				if len(view.History) != 1 || view.History[0].Compute == nil {
					t.Fatalf("missing lifecycle compute: %+v", view)
				}
				run := view.History[0]
				if run.Compute.Status == status {
					return run
				}
				if run.Compute.Status == "failed" || time.Now().After(deadline) {
					t.Fatalf("lifecycle computation did not reach %s: %+v", status, run.Compute)
				}
				time.Sleep(250 * time.Millisecond)
			}
		}
		waitFor("pending")
		dataWorker, stopData := context.WithCancel(ctx)
		defer stopData()
		dataConfig.WorkerContext = dataWorker
		data.NewHandler(dataConfig)
		data.NewHandler(dataConfig)
		failed := waitFor("failed")
		damagedView = c.RecordLifecycle{}
		admin.request("GET", damagedPath, nil, nil, 200, &damagedView)
		if len(damagedView.History) != 1 || damagedView.History[0].Compute == nil {
			t.Fatal("missing history for the damaged event")
		}
		damagedStatus := damagedView.History[0].Compute
		if damagedStatus.Status != "failed" || damagedStatus.FailureCode != "invalid_lifecycle_event" || damagedStatus.InvocationID != "" || damagedStatus.RetryAllowed {
			t.Fatalf("unexpected damaged event status: %+v", damagedStatus)
		}
		var retryError c.Error
		admin.request("POST", damagedPath+"/runs/"+damagedID+"/retry-compute", nil, nil, 409, &retryError)
		if retryError.Code != "compute_retry_unavailable" {
			t.Fatalf("unexpected retry rejection: %s", retryError.Code)
		}
		if !failed.Compute.RetryAllowed || failed.Compute.InvocationID != failed.ID || failed.Compute.FailureCode == "" {
			t.Fatalf("unexpected lifecycle failure: %+v", failed.Compute)
		}
		functionPath := metaServer.URL + "/metadata/definitions/" + compute.Definition.ID
		compute.Definition.Function.Runtime.Source = "def main(inputs):\n    return {'结果': inputs['记录标题']}\n"
		headers := admin.request("PUT", functionPath+"/draft", compute.Definition, map[string]string{"If-Match": `"` + compute.ETag + `"`}, 200, nil)
		admin.request("POST", functionPath+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin.request("POST", path+"/runs/"+failed.ID+"/retry-compute", nil, nil, 204, nil)
		run := waitFor("succeeded")
		lifecycleInvocationID = run.ID
		var result c.Invocation
		admin.request("GET", execServer.URL+"/execution/invocations/"+run.ID, nil, nil, 200, &result)
		if run.Compute.InvocationID != run.ID || string(result.Output[compute.Definition.Function.Output[0].ID]) != string(raw("验收")) {
			t.Fatalf("unexpected lifecycle result: %+v", result)
		}
		recordPath := strings.TrimSuffix(path, "/lifecycle")
		recordHeaders := admin.request("GET", recordPath, nil, nil, 200, nil)
		admin.request("PATCH", recordPath, c.WriteRequest{
			Values: map[string]json.RawMessage{title: raw("流转后修改")},
		}, map[string]string{"If-Match": recordHeaders.Get("ETag")}, 200, nil)
		admin.request("GET", execServer.URL+"/execution/invocations/"+run.ID, nil, nil, 409, nil)
		var count int
		if err := ee.DB().QueryRowContext(ctx, executionFixtureSQL(ee.DB(), "SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND request_key=?"), tenant, "lifecycle/"+run.ID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("want one task for the event, count=%d err=%v", count, err)
		}
		revoked, _ := login(tenant, "admin")
		revoked.t = t
		collection := dataServer.URL + "/data/schemas/" + schema.Definition.ID + "/instances"
		admin.request("POST", collection, c.WriteRequest{Values: map[string]json.RawMessage{schema.Definition.Schema.Properties[0].ID: raw("撤销会话")},
			IdempotencyKey: c.NewID()}, nil, 201, &record)
		path = collection + "/" + record.ID + "/lifecycle"
		pauseLifecycleDelivery.Store(true)
		revoked.request("POST", path+"/transitions", map[string]string{"transitionId": move}, nil, 204, nil)
		revoked.request("POST", metaServer.URL+"/metadata/auth/logout", nil, nil, 204, nil)
		pauseLifecycleDelivery.Store(false)
		denied := waitFor("failed")
		if denied.Compute.InvocationID != "" || denied.Compute.FailureCode != "unauthenticated" {
			t.Fatalf("revoked session admitted a task: %+v", denied.Compute)
		}
		if lifecycleRequests.Load() < 2 {
			t.Fatal("lifecycle delivery did not reach both execution replicas")
		}
	})
	inputID, outputID := fn.Definition.Function.Input[0].ID, fn.Definition.Function.Output[0].ID
	intent := c.InvocationRequest{DefinitionID: fn.Definition.ID, Input: map[string]json.RawMessage{inputID: raw("Hello知识")}}
	async := intent
	async.Async = true
	var job c.Invocation
	jobHeaders := admin.request("POST", execServer.URL+"/execution/invocations", async, map[string]string{"Idempotency-Key": c.NewID()}, 202, &job)
	if job.Status != "queued" || jobHeaders.Get("Location") != "/execution/invocations/"+job.ID {
		t.Fatalf("unexpected asynchronous admission: %+v", job)
	}
	for deadline := time.Now().Add(20 * time.Second); ; {
		var status string
		if err := ee.DB().QueryRowContext(ctx, executionFixtureSQL(ee.DB(), "SELECT status FROM af_execution_invocations WHERE tenant_id=? AND id=?"), tenant, job.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != "queued" && status != "job_running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Python job did not complete")
		}
		time.Sleep(50 * time.Millisecond)
	}
	admin.request("GET", execServer.URL+jobHeaders.Get("Location"), nil, nil, 200, &job)
	if job.Status != "succeeded" || job.Attempt != 1 || string(job.Output[outputID]) != `"7"` {
		t.Fatalf("unexpected asynchronous Python result: %+v", job)
	}
	other.request("GET", execServer.URL+jobHeaders.Get("Location"), nil, nil, 404, nil)
	var jobs c.InvocationPage
	admin.request("GET", execServer.URL+"/execution/invocations", nil, nil, 200, &jobs)
	expectedJobs := map[string]bool{job.ID: true}
	if lifecycleInvocationID != "" {
		expectedJobs[lifecycleInvocationID] = true
	}
	for _, item := range jobs.Data {
		if !expectedJobs[item.ID] || item.Status != "succeeded" {
			t.Fatalf("unexpected own job history: %+v", jobs)
		}
		delete(expectedJobs, item.ID)
	}
	if len(expectedJobs) != 0 {
		t.Fatalf("unexpected own job history: %+v", jobs)
	}
	other.request("GET", execServer.URL+"/execution/invocations", nil, nil, 200, &jobs)
	if len(jobs.Data) != 0 {
		t.Fatalf("job history exposed a foreign tenant: %+v", jobs)
	}
	t.Run("CalendarSchedule", func(t *testing.T) {
		submitter, _ := login(tenant, "admin")
		verifyCalendarScheduleHTTP(t, ee.DB(), submitter, admin, other, tenant, execServer.URL, metaServer.URL, fn.Definition, jobIdentityUnavailable.Store)
	})
	t.Run("DelegatedSchedule", func(t *testing.T) {
		submitter, _ := login(tenant, "admin")
		submitter.t = t
		existing := *admin
		existing.t = t
		revoke := func() {
			rules := append([]c.PermissionRule{}, policy.Current.Rules...)
			savePolicy(append(rules, c.PermissionRule{ID: c.NewID(), RoleID: roleID, Operation: "function.invoke", ResourceID: fn.Definition.ID, Effect: "deny"}))
			t.Cleanup(func() { savePolicy(policy.Current.Rules) })
		}
		verifyDelegatedScheduleHTTP(t, ee.DB(), submitter, &existing, other, tenant, execServer.URL, metaServer.URL, fn.Definition, revoke)
	})
	t.Run("RecordMutationCompute", func(t *testing.T) {
		browser := *admin
		browser.t = t
		title, stage := c.NewID(), c.NewID()
		schema := publish(c.Definition{Kind: c.KindSchema, Name: "记录变更计算", Schema: &c.Schema{
			Mode: "schema_2_db", Properties: []c.Property{{ID: title, Name: "标题", DataType: "string", Required: true}},
			Lifecycle: &c.SchemaLifecycle{InitialStageID: stage, Stages: []c.LifecycleStage{{
				ID: stage, Name: "处理中", ComputeFunctionID: fn.Definition.ID, ComputeOnCreate: true, ComputeOnUpdate: true, ComputeOnLinkCreate: true, ComputeOnLinkDelete: true,
				ComputeInputs: map[string]string{fn.Definition.Function.Input[0].ID: title},
			}}},
		}})
		workers, stop := context.WithCancel(ctx)
		defer stop()
		config := dataConfig
		config.WorkerContext = workers
		data.NewHandler(config)
		data.NewHandler(config)
		path := dataServer.URL + "/data/schemas/" + schema.Definition.ID + "/instances"
		create := c.WriteRequest{Values: map[string]json.RawMessage{title: raw("初次")}, IdempotencyKey: c.NewID()}
		var row c.Instance
		headers := browser.request("POST", path, create, nil, 201, &row)
		browser.request("POST", path, create, nil, 200, nil)
		path += "/" + row.ID
		waitEvent := func(recordPath, kind, output string, expectedCount int) string {
			t.Helper()
			for deadline := time.Now().Add(35 * time.Second); time.Now().Before(deadline); {
				var view c.RecordLifecycle
				_, status := browser.requestStatus("GET", recordPath+"/lifecycle?includeLinkEvents=true", nil, nil, &view, 200, 429)
				if status == http.StatusTooManyRequests {
					time.Sleep(time.Second)
					continue
				}
				if view.StageID != stage || len(view.History) != expectedCount {
					t.Fatal("unexpected stage or number of committed events")
				}
				run := view.History[0]
				if run.EventType != kind || run.TransitionID != "" || run.To != stage || run.Compute == nil {
					t.Fatal("missing mutation computation in history")
				}
				if run.Compute.Status == "succeeded" {
					var invocation c.Invocation
					browser.request("GET", execServer.URL+"/execution/invocations/"+run.ID, nil, nil, 200, &invocation)
					if run.Compute.InvocationID != run.ID || invocation.ID != run.ID || invocation.Status != "succeeded" || string(invocation.Output[fn.Definition.Function.Output[0].ID]) != string(raw(output)) {
						t.Fatal("mutation event produced an unexpected task or result")
					}
					return run.ID
				}
				if run.Compute.Status == "failed" {
					t.Fatalf("mutation computation failed: %s", run.Compute.FailureCode)
				}
				time.Sleep(250 * time.Millisecond)
			}
			t.Fatal("mutation event timed out")
			return ""
		}
		created := waitEvent(path, c.LifecycleCreated, "2", 1)
		change := c.WriteRequest{Values: map[string]json.RawMessage{title: raw("修改后的值")}}
		match := map[string]string{"If-Match": headers.Get("ETag")}
		browser.request("PATCH", path, change, match, 200, nil)
		browser.request("PATCH", path, change, match, 412, nil)
		updated := waitEvent(path, c.LifecycleUpdated, "5", 2)
		browser.request("GET", execServer.URL+"/execution/invocations/"+created, nil, nil, 409, nil)
		link := publish(c.Definition{Kind: c.KindLink, Name: "记录关系事件", Link: &c.Link{SourceSchemaID: schema.Definition.ID, TargetSchemaID: schema.Definition.ID,
			ForwardName: "关联", ReverseName: "被关联", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
		edgePath := dataServer.URL + "/data/links/" + link.Definition.ID + "/instances"
		var edge c.LinkInstance
		eh := browser.request("POST", edgePath, c.LinkWriteRequest{SourceID: row.ID, TargetID: row.ID}, nil, 201, &edge)
		linked := waitEvent(path, c.LifecycleLinkCreated, "5", 3)
		browser.request("DELETE", edgePath+"/"+edge.ID, nil, map[string]string{"If-Match": eh.Get("ETag")}, 204, nil)
		waitEvent(path, c.LifecycleLinkDeleted, "5", 4)
		transaction := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: []c.TransactionLinkCreate{{LinkID: link.Definition.ID, ClientKey: "edge", Source: c.TransactionEndpoint{ID: row.ID}, Target: c.TransactionEndpoint{ID: row.ID}}}}
		var written c.WriteTransactionResult
		txPath := dataServer.URL + "/data/transactions"
		browser.request("POST", txPath, transaction, nil, 200, &written)
		if !written.Committed || len(written.LinkResults) != 1 {
			t.Fatal("missing committed relation")
		}
		browser.request("POST", txPath, transaction, nil, 200, &written)
		if !written.Replayed {
			t.Fatal("missing replayed relation")
		}
		waitEvent(path, c.LifecycleLinkCreated, "5", 5)
		edge = written.LinkResults[0].Instance
		transaction = c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{{LinkID: link.Definition.ID, ClientKey: "remove", ID: edge.ID, IfMatch: `"` + edge.ETag + `"`}}}
		pauseLifecycleDelivery.Store(true)
		defer pauseLifecycleDelivery.Store(false)
		browser.request("POST", txPath, transaction, nil, 200, &written)
		linkDef := metaServer.URL + "/metadata/definitions/" + link.Definition.ID
		linkMatch := map[string]string{"If-Match": `"` + link.ETag + `"`}
		for _, op := range []struct{ method, route string }{{"GET", "/disable-preview"}, {"POST", "/disable"}} {
			var blocked c.Error
			browser.request(op.method, linkDef+op.route, nil, linkMatch, 409, &blocked)
			if blocked.Code != "definition_stage_compute_in_use" {
				t.Fatalf("unexpected pending relation impact: %s", blocked.Code)
			}
		}
		pauseLifecycleDelivery.Store(false)
		waitEvent(path, c.LifecycleLinkDeleted, "5", 6)
		browser.request("GET", linkDef+"/disable-preview", nil, linkMatch, 200, nil)
		browser.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{Username: "link-observer", DisplayName: "流程查看者", Password: password, Enabled: true, RoleIDs: []string{roleID}}, nil, 201, nil)
		observer, _ := login(tenant, "link-observer")
		var visible c.RecordLifecycle
		browser.request("GET", path+"/lifecycle", nil, nil, 200, &visible)
		if len(visible.History) != 2 || visible.History[0].ID != updated || visible.History[1].ID != created {
			t.Fatal("legacy clients must retain their original history types")
		}
		observer.request("GET", path+"/lifecycle?includeLinkEvents=true", nil, nil, 200, &visible)
		if len(visible.History) != 2 || visible.History[0].ID != updated || visible.History[1].ID != created {
			t.Fatal("observer should see only the two record mutations")
		}
		var neighbor c.Instance
		collection := dataServer.URL + "/data/schemas/" + schema.Definition.ID + "/instances"
		create.IdempotencyKey = c.NewID()
		browser.request("POST", collection, create, nil, 201, &neighbor)
		pair := c.TransactionLinkCreate{LinkID: link.Definition.ID, ClientKey: "pair", Source: c.TransactionEndpoint{ID: row.ID}, Target: c.TransactionEndpoint{ID: neighbor.ID}}
		missing := pair
		missing.ClientKey, missing.Target.ID = "missing", c.NewID()
		var rolledBack c.WriteTransactionResult
		browser.request("POST", txPath, c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: []c.TransactionLinkCreate{pair, missing}}, nil, 200, &rolledBack)
		if rolledBack.Committed || rolledBack.Error == nil || rolledBack.Error.Code != "not_found" {
			t.Fatal("missing second endpoint must roll back both links and their events")
		}
		browser.request("POST", txPath, c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: []c.TransactionLinkCreate{pair}}, nil, 200, nil)
		waitEvent(path, c.LifecycleLinkCreated, "5", 7)
		waitEvent(collection+"/"+neighbor.ID, c.LifecycleLinkCreated, "2", 2)
		rules := append([]c.PermissionRule{}, policy.Current.Rules...)
		savePolicy(append(rules, c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "deny", Operation: "link.create", ResourceID: link.Definition.ID}))
		browser.request("GET", execServer.URL+"/execution/invocations/"+linked, nil, nil, 403, nil)
		savePolicy(policy.Current.Rules)
		schema.Definition.Schema.Lifecycle.Stages[0].ComputeOnUpdate = false
		defPath := metaServer.URL + "/metadata/definitions/" + schema.Definition.ID
		headers = browser.request("PUT", defPath+"/draft", schema.Definition, map[string]string{"If-Match": `"` + schema.ETag + `"`}, 200, nil)
		browser.request("POST", defPath+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		browser.request("GET", execServer.URL+"/execution/invocations/"+updated, nil, nil, 409, nil)
	})
	verifyActionRecordReadHTTP(t, admin, other, session.User, execServer.URL, dataServer.URL, publish, savePolicy, policy.Current.Rules, roleID)
	stopWorker()
	t.Run("SplitExecutionProcesses", func(t *testing.T) {
		binary := os.Getenv("ONTOLOGY_TEST_EXECUTION_BINARY")
		if binary == "" {
			t.Skip("set ONTOLOGY_TEST_EXECUTION_BINARY to the locally built execution server")
		}
		second, _ := login(tenant, "admin")
		second.t = t
		verifyExecutionProcesses(t, binary, admin, second, other, metaServer, dataServer, fn.Definition, ee.DB(), func() *executionHTTP {
			fresh, _ := login(tenant, "admin")
			return fresh
		})
	})
	key := c.NewID()
	var result c.Invocation
	admin.request("POST", execServer.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": key}, 201, &result)
	if result.Status != "succeeded" || string(result.Output[outputID]) != `"7"` || result.CodeDigest == "" {
		t.Fatalf("unexpected Python result: %+v", result)
	}
	var replay c.Invocation
	admin.request("POST", execServer.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": key}, 200, &replay)
	if replay.ID != result.ID {
		t.Fatal("replay executed a second task")
	}
	changed := c.InvocationRequest{DefinitionID: fn.Definition.ID, Input: map[string]json.RawMessage{inputID: raw("different intent")}}
	admin.request("POST", execServer.URL+"/execution/invocations", changed, map[string]string{"Idempotency-Key": key}, 409, nil)
	admin.request("POST", execServer.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": c.NewID(), "X-CSRF-Token": ""}, 403, nil)
	resultURL := execServer.URL + "/execution/invocations/" + result.ID
	other.request("GET", resultURL, nil, nil, 404, nil)
	var peer c.User
	admin.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{Username: "peer", DisplayName: "同租户其他用户", Password: password, Enabled: true, RoleIDs: []string{roleID}}, nil, 201, &peer)
	peerClient, _ := login(tenant, "peer")
	peerClient.request("GET", resultURL, nil, nil, 404, nil)
	admin.request("GET", resultURL, nil, nil, 200, &replay)
	actionIntent := c.InvocationRequest{DefinitionID: action.Definition.ID, Input: map[string]json.RawMessage{action.Definition.Action.Input[0].ID: raw("Hello知识")}}
	var actionResult c.Invocation
	admin.request("POST", execServer.URL+"/execution/invocations", actionIntent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &actionResult)
	if actionResult.Status != "succeeded" || string(actionResult.Output[action.Definition.Action.Output[0].ID]) != `"7"` {
		t.Fatalf("Action did not adapt independent parameter IDs: %+v", actionResult)
	}
	denied := append(append([]c.PermissionRule{}, policy.Current.Rules...), c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "deny", Operation: "function.invoke", ResourceID: fn.Definition.ID})
	savePolicy(denied)
	admin.request("GET", resultURL, nil, nil, 403, nil)
	admin.request("POST", execServer.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": key}, 403, nil)
	admin.request("POST", execServer.URL+"/execution/invocations", actionIntent, map[string]string{"Idempotency-Key": c.NewID()}, 403, nil)
	// An Action with its own source requires only its own invoke grant, even
	// when the referenced Function used by another Action is explicitly denied.
	inlineIntent := c.InvocationRequest{DefinitionID: inline.Definition.ID, Input: map[string]json.RawMessage{inline.Definition.Action.Input[0].ID: raw("Hello知识")}}
	inlineKey := c.NewID()
	var inlineResult c.Invocation
	admin.request("POST", execServer.URL+"/execution/invocations", inlineIntent, map[string]string{"Idempotency-Key": inlineKey}, 201, &inlineResult)
	inlineOutputID := inline.Definition.Action.Output[0].ID
	if inlineResult.Kind != c.KindAction || inlineResult.Status != "succeeded" || string(inlineResult.Output[inlineOutputID]) != `"17"` {
		t.Fatalf("native Action did not execute its own source: %+v", inlineResult)
	}
	inlineURL := execServer.URL + "/execution/invocations/" + inlineResult.ID
	admin.request("POST", execServer.URL+"/execution/invocations", inlineIntent, map[string]string{"Idempotency-Key": inlineKey}, 200, &replay)
	if replay.ID != inlineResult.ID {
		t.Fatal("native Action replay executed again")
	}
	other.request("GET", inlineURL, nil, nil, 404, nil)
	peerClient.request("GET", inlineURL, nil, nil, 404, nil)
	inlineDenied := append(append([]c.PermissionRule{}, denied...), c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "deny", Operation: "action.invoke", ResourceID: inline.Definition.ID})
	savePolicy(inlineDenied)
	admin.request("GET", inlineURL, nil, nil, 403, nil)
	admin.request("POST", execServer.URL+"/execution/invocations", inlineIntent, map[string]string{"Idempotency-Key": inlineKey}, 403, nil)
	savePolicy(denied)
	// Saving source is separate from publication. Existing calls keep the
	// current source until publication; afterwards old results are rejected.
	inline.Definition.Action.Runtime.Source = "def main(inputs):\n    return {'字符数': str(len(inputs['正文']) + 20)}\n"
	inline.Definition.Action.TestCases = []c.CallableTestCase{{ID: "usual-note", Name: "常用笔记样例", Input: map[string]json.RawMessage{inline.Definition.Action.Input[0].ID: raw("Hello知识")}}}
	var inlineDraft c.CurrentDefinition
	inlineHeaders := admin.request("PUT", metaServer.URL+"/metadata/definitions/"+inline.Definition.ID+"/draft", inline.Definition, map[string]string{"If-Match": `"` + inline.ETag + `"`}, 200, &inlineDraft)
	admin.request("GET", inlineURL, nil, nil, 200, &replay)
	admin.request("POST", execServer.URL+"/execution/invocations", inlineIntent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &replay)
	if string(replay.Output[inlineOutputID]) != `"17"` {
		t.Fatal("unpublished native Action source was executed")
	}
	var loadedDraft c.CurrentDefinition
	admin.request("GET", metaServer.URL+"/metadata/definitions/"+inline.Definition.ID+"/draft", nil, nil, 200, &loadedDraft)
	if len(loadedDraft.Definition.Action.TestCases) != 1 || string(loadedDraft.Definition.Action.TestCases[0].Input[inline.Definition.Action.Input[0].ID]) != `"Hello知识"` {
		t.Fatal("saved test case did not round trip through metadata")
	}
	draftIntent := inlineIntent
	draftIntent.DraftETag = inlineDraft.ETag
	var draftResult c.Invocation
	draftKey := c.NewID()
	admin.request("POST", execServer.URL+"/execution/invocations", draftIntent, map[string]string{"Idempotency-Key": draftKey}, 201, &draftResult)
	if draftResult.Mode != "draft" || draftResult.DraftETag != inlineDraft.ETag || string(draftResult.Output[inlineOutputID]) != `"27"` {
		t.Fatalf("saved draft did not run independently: %+v", draftResult)
	}
	draftResultURL := execServer.URL + "/execution/invocations/" + draftResult.ID
	other.request("GET", draftResultURL, nil, nil, 404, nil)
	peerClient.request("GET", draftResultURL, nil, nil, 404, nil)
	editDenied := append(append([]c.PermissionRule{}, denied...), c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "deny", Operation: "definition.edit", ResourceID: inline.Definition.ID})
	savePolicy(editDenied)
	admin.request("GET", draftResultURL, nil, nil, 403, nil)
	admin.request("POST", execServer.URL+"/execution/invocations", draftIntent, map[string]string{"Idempotency-Key": draftKey}, 403, nil)
	// Current business calls continue with invoke permission, without edit.
	admin.request("POST", execServer.URL+"/execution/invocations", inlineIntent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &replay)
	if replay.Mode != "current" || string(replay.Output[inlineOutputID]) != `"17"` {
		t.Fatal("draft permission affected current business call")
	}
	savePolicy(denied)
	correctSource := inlineDraft.Definition.Action.Runtime.Source
	inlineDraft.Definition.Action.Runtime.Source = "def main(inputs):\n    结果 = (1 + )\n    return {}\n"
	inlineHeaders = admin.request("PUT", metaServer.URL+"/metadata/definitions/"+inline.Definition.ID+"/draft", inlineDraft.Definition, map[string]string{"If-Match": inlineHeaders.Get("ETag")}, 200, &inlineDraft)
	admin.request("GET", draftResultURL, nil, nil, 409, nil)
	draftIntent.DraftETag = inlineDraft.ETag
	admin.request("POST", execServer.URL+"/execution/invocations", draftIntent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &replay)
	if replay.Status != "failed" || len(replay.Diagnostics) != 1 || replay.Diagnostics[0].Code != "syntax_error" || replay.Diagnostics[0].Line != 2 {
		t.Fatalf("draft syntax location missing: %+v", replay)
	}
	inlineDraft.Definition.Action.Runtime.Source = correctSource
	inlineHeaders = admin.request("PUT", metaServer.URL+"/metadata/definitions/"+inline.Definition.ID+"/draft", inlineDraft.Definition, map[string]string{"If-Match": inlineHeaders.Get("ETag")}, 200, &inlineDraft)
	admin.request("POST", metaServer.URL+"/metadata/definitions/"+inline.Definition.ID+"/publish", nil, map[string]string{"If-Match": inlineHeaders.Get("ETag")}, 200, nil)
	admin.request("GET", draftResultURL, nil, nil, 404, nil)
	admin.request("GET", inlineURL, nil, nil, 409, nil)
	admin.request("POST", execServer.URL+"/execution/invocations", inlineIntent, map[string]string{"Idempotency-Key": inlineKey}, 409, nil)
	admin.request("POST", execServer.URL+"/execution/invocations", inlineIntent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &replay)
	if string(replay.Output[inlineOutputID]) != `"27"` || replay.CodeDigest == inlineResult.CodeDigest {
		t.Fatal("new native Action source did not become effective")
	}
	savePolicy(policy.Current.Rules)
	// New code uses a new snapshot; old results cannot be misinterpreted.
	fn.Definition.Function.Runtime.Source = "def main(inputs):\n    return {'字符数': str(len(inputs['正文']) + 1)}\n"
	var draft c.CurrentDefinition
	headers := admin.request("PUT", metaServer.URL+"/metadata/definitions/"+fn.Definition.ID+"/draft", fn.Definition, map[string]string{"If-Match": `"` + fn.ETag + `"`}, 200, &draft)
	functionDraftIntent := intent
	functionDraftIntent.DraftETag = draft.ETag
	admin.request("POST", execServer.URL+"/execution/invocations", functionDraftIntent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &replay)
	if replay.Mode != "draft" || string(replay.Output[outputID]) != `"8"` {
		t.Fatal("Function draft did not use draft implementation")
	}
	admin.request("POST", metaServer.URL+"/metadata/definitions/"+fn.Definition.ID+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	admin.request("GET", resultURL, nil, nil, 409, nil)
	admin.request("POST", execServer.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &replay)
	if string(replay.Output[outputID]) != `"8"` {
		t.Fatal("new invocation did not use the current source")
	}
	var unpublished c.CurrentDefinition
	admin.request("POST", metaServer.URL+"/metadata/definitions", c.Definition{CategoryID: category.ID, GroupID: group.ID, Kind: c.KindFunction, Name: "未发布草稿试算", Function: &c.Callable{SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    return {}\n"}}}, nil, 201, &unpublished)
	admin.request("POST", execServer.URL+"/execution/invocations", c.InvocationRequest{DefinitionID: unpublished.Definition.ID, DraftETag: unpublished.ETag, Input: map[string]json.RawMessage{}}, map[string]string{"Idempotency-Key": c.NewID()}, 201, &replay)
	if replay.Mode != "draft" || replay.Status != "succeeded" {
		t.Fatalf("unpublished Function draft did not run: %+v", replay)
	}
	admin.request("GET", metaServer.URL+"/metadata/definitions/"+unpublished.Definition.ID, nil, nil, 404, nil)
	slow := publish(c.Definition{Kind: c.KindFunction, Name: "超时计算", Function: &c.Callable{SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 1, Source: "def main(inputs):\n    while True:\n        pass\n"}}})
	admin.request("POST", execServer.URL+"/execution/invocations", c.InvocationRequest{DefinitionID: slow.Definition.ID, Input: map[string]json.RawMessage{}}, map[string]string{"Idempotency-Key": c.NewID()}, 201, &replay)
	if replay.Status != "timed_out" {
		t.Fatalf("expected bounded timeout: %+v", replay)
	}
	encoded, _ := json.Marshal(replay)
	if strings.Contains(string(encoded), "while True") || strings.Contains(string(encoded), "Traceback") {
		t.Fatal("execution disclosed code or traceback")
	}
	verifyMultiLanguageHTTP(t, admin, other, peerClient, execServer.URL, metaServer.URL, publish, savePolicy, policy.Current.Rules, roleID)
	verifyDataWriteTransactionsHTTP(t, admin, other, execServer.URL, dataServer.URL, publish)
	verifyTransactionRecoveryHTTP(t, admin, execConfig, roots, dataServer.URL, publish, savePolicy, policy.Current.Rules, roleID)
	submitter, _ := login(tenant, "admin")
	verifyAsyncWriteRecoveryHTTP(t, admin, submitter, execConfig, ee.DB(), roots, metaServer.URL, dataServer.URL, publish)
	verifyEnumRuntimeHTTP(t, admin, other, execServer.URL, metaServer.URL, dataServer.URL, publish)
	// Authoritative OPA failure closes access even for a persisted success.
	originalURL := opa.URL
	opa.URL = "http://127.0.0.1:1"
	admin.request("GET", execServer.URL+"/execution/invocations/"+actionResult.ID, nil, nil, 503, nil)
	opa.URL = originalURL
	admin.request("POST", metaServer.URL+"/metadata/auth/logout", nil, nil, 204, nil)
	admin.request("GET", resultURL, nil, nil, 401, nil)
	sameUser, _ := login(tenant, "admin")
	sameUser.request("GET", execServer.URL+jobHeaders.Get("Location"), nil, nil, 401, nil)
}

func verifyMultiLanguageHTTP(t *testing.T, admin, other, peer *executionHTTP, execURL, metaURL string, publish func(c.Definition) c.CurrentDefinition, savePolicy func([]c.PermissionRule), baseRules []c.PermissionRule, roleID string) {
	t.Helper()
	var capabilities struct {
		Runtimes, SourceTools       []string
		Invocation, DraftInvocation bool
	}
	admin.request("GET", execURL+"/execution/capabilities", nil, nil, 200, &capabilities)
	if !capabilities.Invocation || !capabilities.DraftInvocation || strings.Join(capabilities.Runtimes, ",") != "python,javascript,go" || strings.Join(capabilities.SourceTools, ",") != "go" {
		t.Fatalf("real capabilities not available: %+v", capabilities)
	}
	for _, language := range []string{"javascript", "go"} {
		t.Logf("verifying current/draft HTTP runtime=%s", language)
		entrypoint, sourceTemplate, badSource := "main", "function main(inputs) { console.log('private'); return {结果: '__VALUE__'}; }", "function main(inputs) {\n const 中文 = ;\n}"
		if language == "go" {
			entrypoint = "Main"
			sourceTemplate = "package main\nimport \"fmt\"\nfunc Main(inputs map[string]any)(map[string]any,error){fmt.Println(\"private\");return map[string]any{\"结果\":\"__VALUE__\"},nil}"
			badSource = "package main\nfunc Main(inputs map[string]any)(map[string]any,error){\n中文 := ;return nil,nil\n}"
		}
		source := func(value string) string { return strings.ReplaceAll(sourceTemplate, "__VALUE__", value) }
		createCallable := func() *c.Callable {
			return &c.Callable{Input: []c.Property{{Name: "金额", DataType: "decimal", Precision: 25, Scale: 2, Required: true}}, Output: []c.Property{{Name: "结果", DataType: "decimal", Precision: 25, Scale: 2, Required: true}}, SideEffects: "none", Runtime: &c.ScriptRuntime{Language: language, Entrypoint: entrypoint, Source: source("9007199254740993.10"), TimeoutSeconds: 30}}
		}
		function := publish(c.Definition{Kind: c.KindFunction, Name: language + "精确计算", Function: createCallable()})
		inline := publish(c.Definition{Kind: c.KindAction, Name: language + "原生动作", Action: createCallable()})
		boundCallable := createCallable()
		boundCallable.Runtime = nil
		boundCallable.FunctionID = function.Definition.ID
		bound := publish(c.Definition{Kind: c.KindAction, Name: language + "绑定动作", Action: boundCallable})
		callable := func(d c.Definition) *c.Callable {
			if d.Kind == c.KindAction {
				return d.Action
			}
			return d.Function
		}
		intent := func(d c.Definition) c.InvocationRequest {
			return c.InvocationRequest{DefinitionID: d.ID, Input: map[string]json.RawMessage{callable(d).Input[0].ID: raw("9007199254740993.10")}}
		}
		invoke := func(request c.InvocationRequest, key string, status int) c.Invocation {
			var result c.Invocation
			admin.request("POST", execURL+"/execution/invocations", request, map[string]string{"Idempotency-Key": key}, status, &result)
			return result
		}
		assertValue := func(result c.Invocation, d c.Definition, value string) {
			t.Helper()
			if result.Status != "succeeded" || string(result.Output[callable(d).Output[0].ID]) != `"`+value+`"` {
				t.Fatalf("%s %s wrong value: %+v", language, d.Kind, result)
			}
		}
		for _, current := range []c.CurrentDefinition{function, inline} {
			request, key := intent(current.Definition), c.NewID()
			result := invoke(request, key, 201)
			assertValue(result, current.Definition, "9007199254740993.10")
			if replay := invoke(request, key, 200); replay.ID != result.ID {
				t.Fatal("multilanguage idempotency executed twice")
			}
			resultURL := execURL + "/execution/invocations/" + result.ID
			other.request("GET", resultURL, nil, nil, 404, nil)
			peer.request("GET", resultURL, nil, nil, 404, nil)
			callable(current.Definition).Runtime.Source = source("9007199254740993.20")
			var draft c.CurrentDefinition
			headers := admin.request("PUT", metaURL+"/metadata/definitions/"+current.Definition.ID+"/draft", current.Definition, map[string]string{"If-Match": `"` + current.ETag + `"`}, 200, &draft)
			assertValue(invoke(request, c.NewID(), 201), current.Definition, "9007199254740993.10")
			draftRequest := request
			draftRequest.DraftETag = draft.ETag
			draftResult := invoke(draftRequest, c.NewID(), 201)
			assertValue(draftResult, draft.Definition, "9007199254740993.20")
			if draftResult.Mode != "draft" || draftResult.DraftETag != draft.ETag {
				t.Fatal("multilanguage draft evidence missing")
			}
			wrong := draftRequest
			wrong.DraftETag = strings.Repeat("0", 64)
			invoke(wrong, c.NewID(), 409)
			callable(draft.Definition).Runtime.Source = badSource
			headers = admin.request("PUT", metaURL+"/metadata/definitions/"+draft.Definition.ID+"/draft", draft.Definition, map[string]string{"If-Match": headers.Get("ETag")}, 200, &draft)
			admin.request("GET", execURL+"/execution/invocations/"+draftResult.ID, nil, nil, 409, nil)
			draftRequest.DraftETag = draft.ETag
			failed := invoke(draftRequest, c.NewID(), 201)
			wantLine := 2
			if language == "go" {
				wantLine = 3
			}
			if failed.Status != "failed" || len(failed.Diagnostics) != 1 || failed.Diagnostics[0].Code != "syntax_error" || failed.Diagnostics[0].Line != wantLine || strings.Contains(string(mustMarshal(failed)), "private") {
				t.Fatalf("%s unsafe syntax diagnostic: %+v", language, failed)
			}
			callable(draft.Definition).Runtime.Source = source("9007199254740993.20")
			headers = admin.request("PUT", metaURL+"/metadata/definitions/"+draft.Definition.ID+"/draft", draft.Definition, map[string]string{"If-Match": headers.Get("ETag")}, 200, &draft)
			admin.request("POST", metaURL+"/metadata/definitions/"+draft.Definition.ID+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
			admin.request("GET", resultURL, nil, nil, 409, nil)
			admin.request("GET", execURL+"/execution/invocations/"+draftResult.ID, nil, nil, 404, nil)
			assertValue(invoke(request, c.NewID(), 201), current.Definition, "9007199254740993.20")
		}
		assertValue(invoke(intent(bound.Definition), c.NewID(), 201), bound.Definition, "9007199254740993.20")
		denyInvoke := append(append([]c.PermissionRule{}, baseRules...), c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "deny", Operation: "function.invoke", ResourceID: function.Definition.ID})
		savePolicy(denyInvoke)
		admin.request("POST", execURL+"/execution/invocations", intent(function.Definition), map[string]string{"Idempotency-Key": c.NewID()}, 403, nil)
		admin.request("POST", execURL+"/execution/invocations", intent(bound.Definition), map[string]string{"Idempotency-Key": c.NewID()}, 403, nil)
		assertValue(invoke(intent(inline.Definition), c.NewID(), 201), inline.Definition, "9007199254740993.20")
		if language == "go" {
			request := c.SourceToolRequest{DefinitionID: function.Definition.ID, Operation: "format", Runtime: createCallable().Runtime}
			var formatted c.SourceToolResult
			admin.request("POST", execURL+"/execution/source-tools", request, nil, 200, &formatted)
			if len(formatted.Diagnostics) != 0 || !strings.Contains(formatted.Source, "func Main(inputs map[string]any) (map[string]any, error)") {
				t.Fatalf("real Go format: %+v", formatted)
			}
			other.request("POST", execURL+"/execution/source-tools", request, nil, 404, nil)
			request.Runtime.Source = badSource
			request.Operation = "check"
			admin.request("POST", execURL+"/execution/source-tools", request, nil, 200, &formatted)
			if len(formatted.Diagnostics) == 0 || formatted.Diagnostics[0].Line != 3 {
				t.Fatalf("real Go check: %+v", formatted)
			}
			request.Runtime.Source = source("9007199254740993.10")
			savePolicy(append(append([]c.PermissionRule{}, baseRules...), c.PermissionRule{ID: c.NewID(), RoleID: roleID, Effect: "deny", Operation: "definition.edit", ResourceID: function.Definition.ID}))
			admin.request("POST", execURL+"/execution/source-tools", request, nil, 403, nil)
			assertValue(invoke(intent(function.Definition), c.NewID(), 201), function.Definition, "9007199254740993.20")
		}
		savePolicy(baseRules)
	}
}

func mustMarshal(value any) []byte { encoded, _ := json.Marshal(value); return encoded }
