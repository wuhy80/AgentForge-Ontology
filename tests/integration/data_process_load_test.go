package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
	metadata "github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

type dataProcessLoadConfig struct {
	warmup, duration, interval, sample time.Duration
	rounds                             int
}

func readDataProcessLoadConfig(getenv func(string) string) (dataProcessLoadConfig, error) {
	cfg := dataProcessLoadConfig{time.Minute, 10 * time.Minute, 500 * time.Millisecond, 10 * time.Second, 3}
	for _, item := range []struct {
		name     string
		dst      *time.Duration
		min, max time.Duration
	}{
		{"WARMUP", &cfg.warmup, time.Second, 5 * time.Minute},
		{"DURATION", &cfg.duration, 10 * time.Second, time.Hour},
		{"INTERVAL", &cfg.interval, 250 * time.Millisecond, 10 * time.Second},
		{"SAMPLE", &cfg.sample, time.Second, time.Minute},
	} {
		if raw := getenv("ONTOLOGY_TEST_DATA_PROCESS_" + item.name); raw != "" {
			value, err := time.ParseDuration(raw)
			if err != nil || value < item.min || value > item.max {
				return cfg, fmt.Errorf("invalid data process %s", item.name)
			}
			*item.dst = value
		}
	}
	if raw := getenv("ONTOLOGY_TEST_DATA_PROCESS_ROUNDS"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 3 {
			return cfg, fmt.Errorf("invalid data process rounds")
		}
		cfg.rounds = value
	}
	if cfg.sample > cfg.duration/2 || cfg.duration/cfg.interval < 20 {
		return cfg, fmt.Errorf("data process window requires at least two samples and twenty arrivals")
	}
	return cfg, nil
}

func TestDataProcessLoadConfiguration(t *testing.T) {
	if _, err := readDataProcessLoadConfig(func(string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"DURATION": "1s", "INTERVAL": "1ms", "SAMPLE": "0s", "ROUNDS": "0", "WARMUP": "1h"} {
		if _, err := readDataProcessLoadConfig(func(name string) string {
			if name == "ONTOLOGY_TEST_DATA_PROCESS_"+key {
				return value
			}
			return ""
		}); err == nil {
			t.Fatal("invalid load configuration accepted", key)
		}
	}
	for _, raw := range []string{"tester@tcp(127.0.0.1:23319)/business", "tester@tcp(192.0.2.1:3306)/security_data_process_test"} {
		if checkDataProcessDSN(raw) == nil {
			t.Fatal("unsafe test database accepted")
		}
	}
	for _, pair := range [][2]string{
		{"tester@tcp(127.0.0.1:23319)/security_data_process_same", "other@tcp(127.0.0.1:23319)/security_data_process_same?parseTime=true"},
		{"tester@tcp(127.0.0.1:23319)/security_data_process_same", "tester@tcp(127.0.0.1:023319)/security_data_process_same"},
	} {
		if checkDataProcessStores(pair[0], pair[1]) == nil {
			t.Fatal("accepted one physical database for both services")
		}
	}
	if checkDataProcessStores("tester@tcp(127.0.0.1:23319)/security_data_process_metadata", "tester@tcp(127.0.0.1:23319)/security_data_process_data") != nil {
		t.Fatal("rejected separate local service stores")
	}
}

func checkDataProcessStores(metadataDSN, dataDSN string) error {
	for _, dsn := range []string{metadataDSN, dataDSN} {
		if err := checkDataProcessDSN(dsn); err != nil {
			return err
		}
	}
	metadataConfig, _ := mysql.ParseDSN(metadataDSN)
	dataConfig, _ := mysql.ParseDSN(dataDSN)
	_, metadataPort, _ := net.SplitHostPort(metadataConfig.Addr)
	_, dataPort, _ := net.SplitHostPort(dataConfig.Addr)
	metadataPortNumber, _ := strconv.Atoi(metadataPort)
	dataPortNumber, _ := strconv.Atoi(dataPort)
	if metadataPortNumber == dataPortNumber && metadataConfig.DBName == dataConfig.DBName {
		return fmt.Errorf("Metadata and Data require separate physical test databases")
	}
	return nil
}

func checkDataProcessDSN(raw string) error {
	conf, err := mysql.ParseDSN(raw)
	if err != nil || conf.Net != "tcp" || !strings.HasPrefix(conf.DBName, "security_data_process_") {
		return fmt.Errorf("explicit security_data_process_ database required")
	}
	host, _, err := net.SplitHostPort(conf.Addr)
	if err != nil || host != "127.0.0.1" {
		return fmt.Errorf("data process test requires loopback database")
	}
	return nil
}

type dataProcessFixture struct {
	tenant                     string
	admin, reader              *publicSecurityHTTP
	model                      c.CurrentDefinition
	link                       c.CurrentDefinition
	rows                       []c.Instance
	name, area, secret, amount string
	policy                     c.PermissionPolicy
	role                       c.Role
}

type dataProcessLoadStats struct {
	mu                                             sync.Mutex
	arrivals, finished, failed, limited, httpCalls int
	replica                                        [2]int
	scenarios                                      map[string][]time.Duration
	httpLatency                                    map[string][]time.Duration
	lag                                            []time.Duration
	firstError                                     string
	active                                         atomic.Int32
}

// Keep only explicitly whitelisted safe audit fields, never raw stderr, URLs,
// user identity, headers, bodies, statements or query results.
type dataProcessAuditTail struct {
	mu       sync.Mutex
	pending  []byte
	dropping bool
	events   []struct {
		Operation  string
		Status     int
		DurationMS int64
	}
}

func (a *dataProcessAuditTail) Write(raw []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	length := len(raw)
	for len(raw) > 0 {
		line, rest, complete := bytes.Cut(raw, []byte{'\n'})
		if len(a.pending)+len(line) > 16<<10 {
			a.pending = nil
			a.dropping = true
		}
		if !a.dropping {
			a.pending = append(a.pending, line...)
		}
		if !complete {
			break
		}
		if !a.dropping {
			a.recordLine(a.pending)
		}
		a.pending = nil
		a.dropping = false
		raw = rest
	}
	return length, nil
}

// Called under mu after a complete bounded log line has arrived. A child
// process's stderr writes may contain fragments or multiple audit records.
func (a *dataProcessAuditTail) recordLine(line []byte) {
	if offset := bytes.IndexByte(line, '{'); offset >= 0 {
		var event platform.AuditEvent
		if json.Unmarshal(bytes.TrimSpace(line[offset:]), &event) == nil && event.Event == "security.request" && event.Service == "data" {
			a.events = append(a.events, struct {
				Operation  string
				Status     int
				DurationMS int64
			}{event.Operation, event.Status, event.DurationMS})
			if len(a.events) > 32 {
				a.events = a.events[len(a.events)-32:]
			}
		}
	}
}

func TestDataProcessAuditEvidence(t *testing.T) {
	audit := &dataProcessAuditTail{}
	line := `{"event":"security.request","service":"data","operation":"instance.create","status":429,"durationMs":17}` + "\n"
	for _, chunk := range []string{"prefix ", line[:21], line[21:] + line, strings.Repeat("x", 20<<10), "\n" + line} {
		if n, err := audit.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatal("audit collector did not consume a process write")
		}
	}
	if len(audit.events) != 3 || len(audit.pending) != 0 || audit.dropping {
		t.Fatal("fragmented or combined process evidence was lost")
	}
	for _, event := range audit.events {
		if event.Operation != "instance.create" || event.Status != 429 || event.DurationMS != 17 {
			t.Fatal("audit evidence did not retain its allowed diagnostic fields")
		}
	}
	for range 40 {
		_, _ = audit.Write([]byte(line))
	}
	if len(audit.events) != 32 {
		t.Fatal("audit evidence grew beyond its fixed bound")
	}
}
func (a *dataProcessAuditTail) Report(t *testing.T, replica int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	start := 0
	if len(a.events) > 12 {
		start = len(a.events) - 12
	}
	for _, event := range a.events[start:] {
		t.Logf("data_process_failure_audit replica=%d operation=%s status=%d duration_ms=%d", replica, event.Operation, event.Status, event.DurationMS)
	}
}

func (s *dataProcessLoadStats) recordHTTP(label string, elapsed time.Duration, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpCalls++
	s.httpLatency[label] = append(s.httpLatency[label], elapsed)
	if status == 429 {
		s.limited++
	}
}

func dataProcessQuantile(values []time.Duration, percent int) int64 {
	if len(values) == 0 {
		return 0
	}
	ordered := slices.Clone(values)
	slices.Sort(ordered)
	index := (len(ordered)*percent+99)/100 - 1
	return ordered[index].Milliseconds()
}

type dataProcessDatabaseMetrics struct {
	lockWaits, lockWaitMS, examined int64
	threads, running, waiting       int64
}

func readDataProcessMetrics(ctx context.Context, db *sql.DB) (dataProcessDatabaseMetrics, error) {
	var result dataProcessDatabaseMetrics
	rows, err := db.QueryContext(ctx, "SHOW GLOBAL STATUS WHERE Variable_name IN ('Innodb_row_lock_waits','Innodb_row_lock_time','Innodb_row_lock_current_waits','Threads_connected','Threads_running')")
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			return result, err
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return result, err
		}
		switch name {
		case "Innodb_row_lock_waits":
			result.lockWaits = n
		case "Innodb_row_lock_time":
			result.lockWaitMS = n
		case "Innodb_row_lock_current_waits":
			result.waiting = n
		case "Threads_connected":
			result.threads = n
		case "Threads_running":
			result.running = n
		}
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(SUM(SUM_ROWS_EXAMINED),0) FROM performance_schema.events_statements_summary_global_by_event_name WHERE EVENT_NAME LIKE 'statement/sql/%'").Scan(&result.examined); err != nil {
		return result, err
	}
	return result, nil
}

// This fixture runs two real Data cmd/server processes. Internal Metadata RPC
// stays loopback HTTP because that executable has no custom TLS test trust
// option; public session and business requests cross the actual TLS gateway.
func TestIndependentDataProcessesMixedLoad(t *testing.T) {
	if os.Getenv("ONTOLOGY_TEST_DATA_PROCESS_LOAD") != "1" {
		t.Skip("set ONTOLOGY_TEST_DATA_PROCESS_LOAD=1 for explicit independent-process mixed load")
	}
	cfg, err := readDataProcessLoadConfig(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	mdsn, ddsn, binary, opa := os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_BINARY"), os.Getenv("ONTOLOGY_TEST_OPA_URL")
	if binary == "" || opa == "" {
		t.Fatal("explicit Data binary and OPA required")
	}
	if err := checkDataProcessStores(mdsn, ddsn); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(cfg.rounds)*(cfg.warmup+cfg.duration)+5*time.Minute)
	defer cancel()
	open := func(dsn string) *storage.Engine {
		engine, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn, MaxOpen: 6, MaxIdle: 2})
		if err != nil {
			t.Fatal("open independent test database")
		}
		t.Cleanup(func() { _ = engine.Close() })
		return engine
	}
	me, de := open(mdsn), open(ddsn)
	if storage.Migrate(ctx, me.DB(), "metadata", append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)) != nil || storage.Migrate(ctx, de.DB(), "data", data.Migrations) != nil {
		t.Fatal("explicit independent fixture migration")
	}
	accounts := identity.NewStore(me.DB(), &platform.OPAAuthorizer{URL: opa}, publicSecurityOrigin)
	fixtures := []*dataProcessFixture{{tenant: "data-process-hot-" + c.NewID()}, {tenant: "data-process-light-" + c.NewID()}}
	const password = "IndependentDataFixture!2026"
	for _, f := range fixtures {
		if accounts.Bootstrap(ctx, f.tenant, "admin", password) != nil {
			t.Fatal("bootstrap independent test tenant")
		}
	}
	t.Cleanup(func() {
		for _, f := range fixtures {
			cleanupOntologyTenant(t, me, de, f.tenant)
			for _, table := range []string{"af_identity_user_group_members", "af_identity_user_groups", "af_identity_sessions", "af_identity_audit", "af_identity_users", "af_identity_roles", "af_identity_tenants"} {
				if _, err := me.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", f.tenant); err != nil {
					t.Error("clean independent identity")
				}
			}
		}
	})
	metaMux := http.NewServeMux()
	protected := platform.ProtectSessionRoutes(serviceToken, true, accounts, metaMux)
	internalMetadata := httptest.NewServer(protected)
	defer internalMetadata.Close()
	metaMux.Handle("/metadata/auth/", accounts.NewHandler())
	metaMux.Handle("/metadata/admin/", accounts.NewHandler())
	metaMux.Handle("POST /internal/identity/session", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var input c.SessionCheck
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			w.WriteHeader(400)
			return
		}
		result, err := accounts.CheckSession(r.Context(), input)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	}))
	metaMux.Handle("POST /internal/authorization/decision", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var input c.AuthorizationCheck
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			w.WriteHeader(400)
			return
		}
		result, err := accounts.Authorize(r.Context(), input.Principal, input.Request)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	}))
	targets := make([]*url.URL, 2)
	stops := make([]func(), 2)
	audits := []*dataProcessAuditTail{{}, {}}
	start := func(index int) {
		listenAddress := "127.0.0.1:0"
		if targets[index] != nil {
			listenAddress = targets[index].Host
		}
		listener, err := net.Listen("tcp4", listenAddress)
		if err != nil {
			t.Fatal(err)
		}
		addr := listener.Addr().String()
		_ = listener.Close()
		processCtx, stop := context.WithCancel(ctx)
		cmd := exec.CommandContext(processCtx, binary)
		for _, value := range os.Environ() {
			if !strings.HasPrefix(value, "ONTOLOGY_") && !strings.HasPrefix(value, "GOMAXPROCS=") {
				cmd.Env = append(cmd.Env, value)
			}
		}
		cmd.Env = append(cmd.Env, "GOMAXPROCS=2", "ONTOLOGY_MYSQL_DSN="+ddsn, "ONTOLOGY_LISTEN="+addr, "ONTOLOGY_METADATA_URL="+internalMetadata.URL, "ONTOLOGY_SERVICE_TOKEN="+serviceToken, "ONTOLOGY_CURSOR_SECRET="+cursorSecret, "ONTOLOGY_TRUSTED_PROXY_CIDRS=127.0.0.1/32")
		cmd.Stdout, cmd.Stderr = io.Discard, audits[index]
		if cmd.Start() != nil {
			stop()
			t.Fatal("start actual Data cmd/server process")
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		var once sync.Once
		stops[index] = func() { once.Do(func() { stop(); <-done }) }
		t.Cleanup(stops[index])
		targets[index], _ = url.Parse("http://" + addr)
		client := &http.Client{Timeout: time.Second}
		ready := false
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
			response, err := client.Get(targets[index].String() + "/readyz")
			if err == nil {
				_ = response.Body.Close()
				if response.StatusCode == 200 {
					ready = true
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !ready {
			t.Fatal("actual Data process readiness failed")
		}
		t.Logf("data_process replica=%d pid=%d GOMAXPROCS=2", index, cmd.Process.Pid)
	}
	start(0)
	start(1)
	metaMux.Handle("/", metadata.NewHandler(metadata.Config{Engine: me, Authorizer: accounts, SessionChecker: accounts, CallablePolicyReferences: accounts, DataURL: targets[0].String(), ServiceToken: serviceToken}))
	proxies := make([]*httputil.ReverseProxy, 2)
	for index := range proxies {
		target := targets[index]
		proxies[index] = &httputil.ReverseProxy{Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			req.Out.Host = req.In.Host
			req.Out.Header.Set("X-Forwarded-Proto", "https")
		}, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(502)
		}}
	}
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/metadata/") {
			protected.ServeHTTP(w, r)
			return
		}
		index, _ := strconv.Atoi(r.Header.Get("X-Fixture-Replica"))
		r.Header.Del("X-Fixture-Replica")
		if index < 0 || index > 1 {
			w.WriteHeader(400)
			return
		}
		proxies[index].ServeHTTP(w, r)
	}))
	defer gateway.Close()
	client := gateway.Client()
	client.Timeout = 20 * time.Second
	login := func(tenant, name string) *publicSecurityHTTP {
		browser := &publicSecurityHTTP{t: t, client: client}
		var session c.Session
		headers := browser.request("POST", gateway.URL+"/metadata/auth/login", c.LoginRequest{Tenant: tenant, Username: name, Password: password}, nil, 200, &session)
		response := http.Response{Header: headers}
		browser.cookies, browser.csrf = response.Cookies(), session.CSRFToken
		return browser
	}
	for _, f := range fixtures {
		f.admin = login(f.tenant, "admin")
		var category, group c.Organization
		f.admin.request("POST", gateway.URL+"/metadata/categories", map[string]string{"name": "独立进程验收"}, nil, 201, &category)
		f.admin.request("POST", gateway.URL+"/metadata/groups", map[string]string{"name": "合成资料", "categoryId": category.ID}, nil, 201, &group)
		publish := func(d c.Definition) c.CurrentDefinition {
			d.CategoryID, d.GroupID = category.ID, group.ID
			var draft, current c.CurrentDefinition
			header := f.admin.request("POST", gateway.URL+"/metadata/definitions", d, nil, 201, &draft)
			path := gateway.URL + "/metadata/definitions/" + draft.Definition.ID
			f.admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
			f.admin.request("GET", path, nil, nil, 200, &current)
			return current
		}
		f.name, f.area, f.secret, f.amount = c.NewID(), c.NewID(), c.NewID(), c.NewID()
		f.model = publish(c.Definition{Kind: c.KindSchema, Name: "进程负载资料", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: f.name, Name: "名称", DataType: "string", Required: true}, {ID: f.area, Name: "范围", DataType: "string", Required: true}, {ID: f.secret, Name: "私有值", DataType: "text", Nullable: true}, {ID: f.amount, Name: "数额", DataType: "decimal", Precision: 22, Scale: 2, Required: true}}}})
		f.link = publish(c.Definition{Kind: c.KindLink, Name: "资料互引", Link: &c.Link{SourceSchemaID: f.model.Definition.ID, TargetSchemaID: f.model.Definition.ID, ForwardName: "引用", ReverseName: "被引用", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}})
		for index := 0; index < 128; index++ {
			area := "public"
			if index%2 == 1 {
				area = "private"
			}
			var row c.Instance
			f.admin.request("POST", gateway.URL+"/data/schemas/"+f.model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{f.name: raw(fmt.Sprintf("seed-%03d", index)), f.area: raw(area), f.secret: raw("合成隐藏值"), f.amount: raw("9007199254740993.10")}}, nil, 201, &row)
			f.rows = append(f.rows, row)
		}
		for index := 1; index <= 16; index++ {
			f.admin.request("POST", gateway.URL+"/data/links/"+f.link.Definition.ID+"/instances", c.LinkWriteRequest{SourceID: f.rows[0].ID, TargetID: f.rows[index].ID}, nil, 201, nil)
		}
		f.admin.request("POST", gateway.URL+"/metadata/admin/roles", c.RoleInput{Name: "受限读取"}, nil, 201, &f.role)
		f.admin.request("POST", gateway.URL+"/metadata/admin/users", c.UserInput{Username: "reader", DisplayName: "受限负载用户", Password: password, Enabled: true, RoleIDs: []string{f.role.ID}}, nil, 201, nil)
		var policy c.PolicyRecord
		f.admin.request("GET", gateway.URL+"/metadata/admin/policy", nil, nil, 200, &policy)
		f.policy = policy.Current
		for _, operation := range []string{"instance.query", "instance.read"} {
			f.policy.Rules = append(f.policy.Rules, c.PermissionRule{ID: c.NewID(), RoleID: f.role.ID, Operation: operation, ResourceID: f.model.Definition.ID, Effect: "allow", ReadFields: []string{f.name, f.area, f.amount}, RowFilter: &c.Expression{Op: "eq", Field: f.area, Value: raw("public")}})
		}
		f.policy.Rules = append(f.policy.Rules, c.PermissionRule{ID: c.NewID(), RoleID: f.role.ID, Operation: "link.query", ResourceID: f.link.Definition.ID, Effect: "allow"})
		header := f.admin.request("PUT", gateway.URL+"/metadata/admin/policy", f.policy, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, nil)
		f.admin.request("POST", gateway.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
		f.reader = login(f.tenant, "reader")
	}
	query := func(f *dataProcessFixture) c.QuerySpec {
		return c.QuerySpec{From: c.Source{SchemaID: f.model.Definition.ID}, Select: []string{f.name, f.area, f.amount}, Where: &c.Expression{Op: "ne", Field: f.area, Value: raw("temporary")}, OrderBy: []c.Order{{Field: f.name, Direction: "asc"}}, Page: c.Page{Limit: 16}}
	}
	// Functional boundaries precede all timed windows.
	for replica := 0; replica < 2; replica++ {
		headers := map[string]string{"X-Fixture-Replica": strconv.Itoa(replica)}
		var page c.QueryResult
		fixtures[0].reader.request("POST", gateway.URL+"/data/query", query(fixtures[0]), headers, 200, &page)
		if len(page.Data) != 16 || page.NextCursor == "" {
			t.Fatal("reader pagination precondition")
		}
		for _, row := range page.Data {
			if string(row.Values[fixtures[0].area]) != `"public"` || row.Values[fixtures[0].secret] != nil {
				t.Fatal("restricted page disclosed hidden content")
			}
		}
		fixtures[1].admin.request("POST", gateway.URL+"/data/query", query(fixtures[0]), headers, 404, nil)
		bad := query(fixtures[0])
		bad.Select = []string{fixtures[0].secret}
		fixtures[0].reader.request("POST", gateway.URL+"/data/query", bad, headers, 403, nil)
		bad = query(fixtures[0])
		bad.Page.Limit = 101
		fixtures[0].admin.request("POST", gateway.URL+"/data/query", bad, headers, 422, nil)
	}
	// Save an authentic cursor, change its authorization evidence, reject it on
	// the other process, then restore and obtain a fresh session.
	var firstPage c.QueryResult
	fixtures[0].reader.request("POST", gateway.URL+"/data/query", query(fixtures[0]), nil, 200, &firstPage)
	var latest c.PolicyRecord
	f := fixtures[0]
	f.admin.request("GET", gateway.URL+"/metadata/admin/policy", nil, nil, 200, &latest)
	changed := f.policy
	changed.Rules = append(slices.Clone(f.policy.Rules), c.PermissionRule{ID: c.NewID(), RoleID: f.role.ID, Operation: "instance.query", ResourceID: f.model.Definition.ID, Effect: "deny"})
	header := f.admin.request("PUT", gateway.URL+"/metadata/admin/policy", changed, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 200, nil)
	f.admin.request("POST", gateway.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
	stale := query(f)
	stale.Page.Cursor = firstPage.NextCursor
	f.reader.request("POST", gateway.URL+"/data/query", stale, map[string]string{"X-Fixture-Replica": "1"}, 403, nil)
	f.admin.request("GET", gateway.URL+"/metadata/admin/policy", nil, nil, 200, &latest)
	header = f.admin.request("PUT", gateway.URL+"/metadata/admin/policy", f.policy, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 200, nil)
	f.admin.request("POST", gateway.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": header.Get("ETag")}, 200, nil)
	f.reader = login(f.tenant, "reader")
	f.reader.request("POST", gateway.URL+"/data/query", stale, map[string]string{"X-Fixture-Replica": "1"}, 422, nil)
	t.Log("two actual Data processes: public TLS Cookie/CSRF, tenant/row/column, budget and policy-bound cursor probes passed; internal Metadata is loopback HTTP")
	call := func(stats *dataProcessLoadStats, browser *publicSecurityHTTP, replica int, label, method, path string, body any, extra map[string]string, want int, out any) error {
		var payload io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				return fmt.Errorf("encode request")
			}
			payload = bytes.NewReader(raw)
		}
		req := browser.newRequest(method, gateway.URL+path, payload, map[string]string{"X-Fixture-Replica": strconv.Itoa(replica)}).WithContext(ctx)
		for key, value := range extra {
			req.Header.Set(key, value)
		}
		began := time.Now()
		response, err := client.Do(req)
		if err != nil {
			stats.recordHTTP(label, time.Since(began), 0)
			return fmt.Errorf("transport failed")
		}
		defer response.Body.Close()
		encoded, err := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
		stats.recordHTTP(label, time.Since(began), response.StatusCode)
		if err != nil || len(encoded) > 2<<20 {
			return fmt.Errorf("response budget")
		}
		if response.StatusCode != want {
			var failure c.Error
			_ = json.Unmarshal(encoded, &failure)
			return fmt.Errorf("%s replica=%d status=%d want=%d code=%s duration_ms=%d", label, replica, response.StatusCode, want, failure.Code, time.Since(began).Milliseconds())
		}
		if !strings.Contains(response.Header.Get("Cache-Control"), "no-store") {
			return fmt.Errorf("cache policy")
		}
		if out != nil && json.Unmarshal(encoded, out) != nil {
			return fmt.Errorf("response format")
		}
		return nil
	}
	run := func(stats *dataProcessLoadStats, index int, scheduled time.Time) error {
		tenant := 0
		if index%10 == 9 {
			tenant = 1
		}
		f := fixtures[tenant]
		replica := (index / 2) % 2
		kind := []string{"query", "restricted", "aggregate", "relation", "crud"}[(index+index/10)%5]
		began := scheduled
		stats.active.Add(1)
		defer stats.active.Add(-1)
		defer func() {
			stats.mu.Lock()
			stats.replica[replica]++
			stats.scenarios[kind] = append(stats.scenarios[kind], time.Since(began))
			stats.mu.Unlock()
		}()
		path := "/data/query"
		spec := query(f)
		var result c.QueryResult
		switch kind {
		case "query", "restricted":
			browser := f.admin
			if kind == "restricted" {
				browser = f.reader
			}
			if err := call(stats, browser, replica, kind, "POST", path, spec, nil, 200, &result); err != nil {
				return err
			}
			if len(result.Data) != 16 || !result.HasMore {
				return fmt.Errorf("page cardinality")
			}
			for _, row := range result.Data {
				if string(row.Values[f.amount]) != `"9007199254740993.10"` || kind == "restricted" && (string(row.Values[f.area]) != `"public"` || row.Values[f.secret] != nil) {
					return fmt.Errorf("page value or authorization")
				}
			}
			spec.Page.Cursor = result.NextCursor
			var next c.QueryResult
			if err := call(stats, browser, 1-replica, kind+"-next", "POST", path, spec, nil, 200, &next); err != nil {
				return err
			}
			if len(next.Data) != 16 || next.Data[0].ID == result.Data[0].ID {
				return fmt.Errorf("cross-process pagination")
			}
		case "aggregate":
			spec.Select = nil
			spec.OrderBy = nil
			spec.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mCount", Op: "count"}, {ID: "mSum", Op: "sum", Field: f.amount}}}
			if err := call(stats, f.admin, replica, kind, "POST", path, spec, nil, 200, &result); err != nil {
				return err
			}
			if len(result.AggregateRows) != 1 || string(result.AggregateRows[0].Values["mCount"]) != `"128"` || string(result.AggregateRows[0].Values["mSum"]) != `"1152921504606847116.80"` {
				return fmt.Errorf("aggregate exact value")
			}
		case "relation":
			spec.Via = &c.LinkTraversal{LinkID: f.link.Definition.ID, Direction: "out", InstanceID: f.rows[0].ID}
			spec.Page.Limit = 20
			if err := call(stats, f.reader, replica, kind, "POST", path, spec, nil, 200, &result); err != nil {
				return err
			}
			if len(result.Data) != 8 || result.HasMore {
				return fmt.Errorf("authorized relation cardinality")
			}
			for _, row := range result.Data {
				if string(row.Values[f.area]) != `"public"` {
					return fmt.Errorf("hidden relation target")
				}
			}
		case "crud":
			base := "/data/schemas/" + f.model.Definition.ID + "/instances"
			key := c.NewID()
			var row c.Instance
			input := c.WriteRequest{IdempotencyKey: key, Values: map[string]json.RawMessage{f.name: raw("temporary-" + key), f.area: raw("temporary"), f.amount: raw("9007199254740993.10")}}
			if err := call(stats, f.admin, replica, "create", "POST", base, input, nil, 201, &row); err != nil {
				return err
			}
			var replay c.Instance
			if err := call(stats, f.admin, 1-replica, "replay", "POST", base, input, nil, 200, &replay); err != nil {
				return err
			}
			if replay.ID != row.ID || replay.ETag != row.ETag {
				return fmt.Errorf("create replay identity")
			}
			var patched c.Instance
			patch := c.WriteRequest{Values: map[string]json.RawMessage{f.name: raw("updated-" + key)}}
			if err := call(stats, f.admin, 1-replica, "patch", "PATCH", base+"/"+row.ID, patch, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 200, &patched); err != nil {
				return err
			}
			if patched.ID != row.ID || patched.ETag == row.ETag {
				return fmt.Errorf("patch concurrency token")
			}
			if err := call(stats, f.admin, replica, "stale-patch", "PATCH", base+"/"+row.ID, c.WriteRequest{Values: patch.Values}, map[string]string{"If-Match": strconv.Quote(row.ETag)}, 412, nil); err != nil {
				return err
			}
			if err := call(stats, f.admin, replica, "delete", "DELETE", base+"/"+row.ID, nil, map[string]string{"If-Match": strconv.Quote(patched.ETag)}, 204, nil); err != nil {
				return err
			}
			if err := call(stats, f.admin, 1-replica, "deleted-read", "GET", base+"/"+row.ID, nil, nil, 404, nil); err != nil {
				return err
			}
		}
		return nil
	}
	for round := 1; round <= cfg.rounds; round++ {
		stats := func() *dataProcessLoadStats {
			return &dataProcessLoadStats{scenarios: map[string][]time.Duration{}, httpLatency: map[string][]time.Duration{}}
		}
		for _, phase := range []struct {
			name     string
			duration time.Duration
		}{{"warmup", cfg.warmup}, {"measured", cfg.duration}} {
			current := stats()
			before, err := readDataProcessMetrics(ctx, de.DB())
			if err != nil {
				t.Fatal("isolated server-wide database metrics unavailable")
			}
			start := time.Now()
			next := start
			sample := start.Add(cfg.sample)
			index := 0
			missed := 0
			var requests sync.WaitGroup
			slots := make(chan struct{}, 4)
			for time.Since(start) < phase.duration {
				select {
				case <-ctx.Done():
					t.Fatal("data process load deadline")
				case <-time.After(time.Until(next)):
				}
				if time.Since(start) >= phase.duration {
					break
				}
				lag := time.Since(next)
				// Never catch up a delayed scheduler by sending a hidden burst.
				// Missed arrivals stay explicit and affect the actual-rate gate.
				if lag >= cfg.interval {
					skip := int(lag / cfg.interval)
					missed += skip
					index += skip
					next = next.Add(time.Duration(skip) * cfg.interval)
					lag = time.Since(next)
				}
				current.mu.Lock()
				current.arrivals++
				current.lag = append(current.lag, lag)
				current.mu.Unlock()
				select {
				case slots <- struct{}{}:
				default:
					requests.Wait()
					t.Fatal("fixed arrival exceeded four bounded client scenarios")
				}
				requests.Add(1)
				go func(number int, scheduled time.Time) {
					defer requests.Done()
					defer func() { <-slots }()
					failure := run(current, number, scheduled)
					current.mu.Lock()
					defer current.mu.Unlock()
					current.finished++
					if failure != nil {
						current.failed++
						if current.firstError == "" {
							current.firstError = failure.Error()
						}
					}
				}(index, next)
				index++
				next = next.Add(cfg.interval)
				if time.Now().After(sample) {
					metrics, err := readDataProcessMetrics(ctx, de.DB())
					if err != nil {
						t.Fatal("isolated database sample unavailable")
					}
					current.mu.Lock()
					t.Logf("data_process_sample round=%d phase=%s elapsed_s=%.1f arrivals=%d completed=%d http=%d errors=%d limited=%d active=%d missed=%d db_connections=%d db_running=%d db_current_waits=%d", round, phase.name, time.Since(start).Seconds(), current.arrivals, current.finished, current.httpCalls, current.failed, current.limited, current.active.Load(), missed, metrics.threads, metrics.running, metrics.waiting)
					current.mu.Unlock()
					sample = sample.Add(cfg.sample)
				}
				current.mu.Lock()
				failed := current.firstError
				current.mu.Unlock()
				if failed != "" {
					break
				}
			}
			draining := time.Now()
			requests.Wait()
			drain := time.Since(draining)
			if current.firstError != "" {
				for index, audit := range audits {
					audit.Report(t, index)
				}
				if metrics, err := readDataProcessMetrics(ctx, de.DB()); err == nil {
					t.Logf("data_process_failure_database connections=%d running=%d current_waits=%d lock_waits_delta=%d lock_wait_ms_delta=%d", metrics.threads, metrics.running, metrics.waiting, metrics.lockWaits-before.lockWaits, metrics.lockWaitMS-before.lockWaitMS)
				}
				t.Fatalf("data process round=%d phase=%s failed=%d %s", round, phase.name, current.failed, current.firstError)
			}
			actual := float64(current.arrivals) / phase.duration.Seconds()
			target := float64(time.Second) / float64(cfg.interval)
			if actual < target*.95 || current.failed != 0 || current.limited != 0 || current.arrivals != current.finished || current.replica[0] == 0 || current.replica[1] == 0 {
				t.Fatal("data process load did not meet actual arrival or correctness gates")
			}
			if phase.name == "measured" {
				after, err := readDataProcessMetrics(ctx, de.DB())
				if err != nil {
					t.Fatal("isolated database final metrics unavailable")
				}
				t.Logf("data_process_database round=%d whole_isolated_server=true rows_examined_delta=%d row_lock_waits_delta=%d row_lock_wait_ms_delta=%d", round, after.examined-before.examined, after.lockWaits-before.lockWaits, after.lockWaitMS-before.lockWaitMS)
				for _, kind := range []string{"query", "restricted", "aggregate", "relation", "crud"} {
					values := current.scenarios[kind]
					t.Logf("data_process_result round=%d scenario=%s n=%d P95_ms=%d P99_ms=%d", round, kind, len(values), dataProcessQuantile(values, 95), dataProcessQuantile(values, 99))
				}
				for _, label := range []string{"create", "replay", "patch", "stale-patch", "delete", "deleted-read", "query", "query-next", "restricted", "restricted-next", "aggregate", "relation"} {
					values := current.httpLatency[label]
					t.Logf("data_process_http round=%d kind=%s n=%d P95_ms=%d P99_ms=%d", round, label, len(values), dataProcessQuantile(values, 95), dataProcessQuantile(values, 99))
				}
				t.Logf("data_process_round_complete round=%d duration_s=%.1f arrivals=%d missed=%d actual_scenarios_per_s=%.3f http=%d replica_scenarios=%v lag_P99_ms=%d drain_ms=%d errors=%d limited=%d", round, phase.duration.Seconds(), current.arrivals, missed, actual, current.httpCalls, current.replica, dataProcessQuantile(current.lag, 99), drain.Milliseconds(), current.failed, current.limited)
			}
		}
	}
	// An actual stopped process must fail at the TLS gateway, not silently route
	// to the live replica; this separate failure window is outside timed load.
	stops[1]()
	var ignored c.QueryResult
	fixtures[0].admin.request("POST", gateway.URL+"/data/query", query(fixtures[0]), map[string]string{"X-Fixture-Replica": "1"}, 502, nil)
	fixtures[0].admin.request("POST", gateway.URL+"/data/query", query(fixtures[0]), map[string]string{"X-Fixture-Replica": "0"}, 200, &ignored)
	if len(ignored.Data) != 16 {
		t.Fatal("remaining real process did not preserve service")
	}
	start(1)
	fixtures[0].admin.request("POST", gateway.URL+"/data/query", query(fixtures[0]), map[string]string{"X-Fixture-Replica": "1"}, 200, &ignored)
	if len(ignored.Data) != 16 {
		t.Fatal("restarted real process did not recover current query")
	}
	t.Log("separate process-fault window: stopped replica returns502; surviving replica remains correct; restarted replica accepts the original session")
}
