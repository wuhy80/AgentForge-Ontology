package integration_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

// DB-01 uses three disposable, initially empty databases. The launcher owns
// their lifetime. Only the language runner is a fixture. The handlers, OPA,
// managed tables, outboxes, delivery worker and durable job worker are real.
// Reopening replaces the TLS servers, stores and pools in this Go process.
func TestPostgreSQLThreeServiceWorkflow(t *testing.T) {
	targets := allPGTargets{
		metadata:  os.Getenv("ONTOLOGY_TEST_ALLPG_METADATA_DSN"),
		data:      os.Getenv("ONTOLOGY_TEST_ALLPG_DATA_DSN"),
		execution: os.Getenv("ONTOLOGY_TEST_ALLPG_EXECUTION_DSN"),
		opa:       os.Getenv("ONTOLOGY_TEST_OPA_URL"),
	}
	if targets.metadata == "" && targets.data == "" && targets.execution == "" {
		t.Skip("set the three ONTOLOGY_TEST_ALLPG_*_DSN values and ONTOLOGY_TEST_OPA_URL for DB-01")
	}
	targets.validate(t)
	tenant := "allpg-" + c.NewID()
	var admin executionHTTP
	var fn, source, target, link c.CurrentDefinition
	var good, conflict c.WriteTransactionRequest
	var committed, failed c.WriteTransactionResult
	var eventID string
	title, code, stage := c.NewID(), c.NewID(), c.NewID()

	// Each subtest drains its workers and closes all three servers and pools
	// before the next one starts. Reuse the original browser session.
	if !t.Run("PublishRollbackAndQueue", func(t *testing.T) {
		s := targets.start(t, &admin, tenant, true)
		var category, group c.Organization
		admin.request("POST", s.metaURL+"/metadata/categories", c.Organization{Name: "联合验证"}, nil, 201, &category)
		admin.request("POST", s.metaURL+"/metadata/groups", c.Organization{Name: "资料", CategoryID: category.ID}, nil, 201, &group)
		publish := func(d c.Definition) c.CurrentDefinition {
			t.Helper()
			current := publishExecutionDefinition(&admin, s.metaURL, category.ID, group.ID, d)
			if current.Status != "active" || current.Definition.TenantID != tenant || current.ETag == "" {
				t.Fatalf("%s was not activated", d.Kind)
			}
			return current
		}
		fn = publish(executionLengthFunction())
		source = publish(c.Definition{Kind: c.KindSchema, Name: "文章", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: title, Name: "标题", DataType: "string", Required: true}},
			Lifecycle: &c.SchemaLifecycle{InitialStageID: stage, Stages: []c.LifecycleStage{{
				ID: stage, Name: "已登记", ComputeOnLinkCreate: true, ComputeFunctionID: fn.Definition.ID,
				ComputeInputs: map[string]string{fn.Definition.Function.Input[0].ID: title},
			}}},
		}})
		target = publish(c.Definition{Kind: c.KindSchema, Name: "封面", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: code, Name: "编号", DataType: "string", Required: true}},
		}})
		link = publish(c.Definition{Kind: c.KindLink, Name: "文章封面", Link: &c.Link{
			SourceSchemaID: source.Definition.ID, TargetSchemaID: target.Definition.ID,
			ForwardName: "使用封面", ReverseName: "所属文章", Cardinality: "1:1", OnDelete: "restrict",
			StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		}})

		create := func(schema, key, field, value string) c.TransactionOperation {
			return c.TransactionOperation{SchemaID: schema, Operation: "create", ClientKey: key,
				Values: map[string]json.RawMessage{field: raw(value)}}
		}
		edge := func(key, to string) c.TransactionLinkCreate {
			return c.TransactionLinkCreate{LinkID: link.Definition.ID, ClientKey: key,
				Source: c.TransactionEndpoint{ClientKey: "article"}, Target: c.TransactionEndpoint{ClientKey: to}}
		}
		good = c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{
			create(source.Definition.ID, "article", title, "联合验证"),
			create(target.Definition.ID, "cover", code, "A"),
		}, Links: []c.TransactionLinkCreate{edge("first", "cover")}}

		// The second edge violates 1:1 after the first edge has emitted
		// its lifecycle event. Only the failure receipt may survive.
		conflict = good
		conflict.IdempotencyKey = c.NewID()
		conflict.Operations = append(conflict.Operations, create(target.Definition.ID, "other", code, "B"))
		conflict.Links = append(conflict.Links, edge("second", "other"))
		txURL := s.dataURL + "/data/transactions"
		admin.request("POST", txURL, conflict, nil, 200, &failed)
		if !failed.Atomic || failed.Committed || failed.Replayed || failed.Status != "failed" ||
			failed.Error == nil || failed.Error.Code != "constraint_conflict" || len(failed.Results)+len(failed.LinkResults) != 0 {
			t.Fatal("expected an atomic cardinality failure without partial results")
		}
		s.checkWrites(t, source.Definition.ID, target.Definition.ID, link.Definition.ID, 0)
		admin.request("POST", txURL, good, nil, 200, &committed)
		if !committed.Atomic || !committed.Committed || committed.Replayed || committed.Status != "committed" ||
			committed.Error != nil || len(committed.Results) != 2 || len(committed.LinkResults) != 1 {
			t.Fatal("expected two objects and one managed edge in the first successful receipt")
		}
		left, right, relation := committed.Results[0], committed.Results[1], committed.LinkResults[0].Instance
		if left.ID == "" || right.ID == "" || relation.ID == "" || relation.LinkID != link.Definition.ID ||
			relation.SourceID != left.ID || relation.TargetID != right.ID {
			t.Fatal("transaction did not bind the edge to its object results")
		}
		s.checkWrites(t, source.Definition.ID, target.Definition.ID, link.Definition.ID, 1)
		eventID = s.event(t, &admin, left, stage, "", "pending")
		s.startWorkers(t, false)
		s.event(t, &admin, left, stage, eventID, "queued")
		s.checkJob(t, &admin, eventID, fn.Definition, "queued")
	}) || eventID == "" {
		return
	}

	if !t.Run("ResumeQueuedJob", func(t *testing.T) {
		s := targets.start(t, &admin, tenant, false)
		s.event(t, &admin, committed.Results[0], stage, eventID, "queued")
		s.checkJob(t, &admin, eventID, fn.Definition, "queued")
		s.startWorkers(t, true)
		s.event(t, &admin, committed.Results[0], stage, eventID, "succeeded")
		s.checkJob(t, &admin, eventID, fn.Definition, "succeeded")
	}) {
		return
	}

	t.Run("ReopenAndReplay", func(t *testing.T) {
		s := targets.start(t, &admin, tenant, false)
		for _, want := range []c.CurrentDefinition{fn, source, target, link} {
			var got c.CurrentDefinition
			admin.request("GET", s.metaURL+"/metadata/definitions/"+want.Definition.ID, nil, nil, 200, &got)
			if got.Status != "active" || got.ETag != want.ETag || got.Definition.ID != want.Definition.ID {
				t.Fatalf("changed %s after reopen", want.Definition.Kind)
			}
			allPGCount(t, s.me, 1, `SELECT count(*) FROM af_meta_outbox
				WHERE tenant_id=$1 AND object_id=$2 AND event_type='definition.activated'`, tenant, want.Definition.ID)
		}
		for _, receipt := range []struct {
			request c.WriteTransactionRequest
			want    c.WriteTransactionResult
		}{{conflict, failed}, {good, committed}} {
			receipt.want.Replayed = true
			for _, path := range []string{"/data/transactions/status", "/data/transactions"} {
				var got c.WriteTransactionResult
				admin.request("POST", s.dataURL+path, receipt.request, nil, 200, &got)
				if !reflect.DeepEqual(got, receipt.want) {
					t.Fatalf("%s changed the %s receipt", path, receipt.want.Status)
				}
			}
		}
		for i, row := range committed.Results {
			var got c.Instance
			admin.request("GET", s.dataURL+"/data/schemas/"+row.SchemaID+"/instances/"+row.ID, nil, nil, 200, &got)
			if got.ID != row.ID || got.ETag != row.ETag || !reflect.DeepEqual(got.Values, good.Operations[i].Values) {
				t.Fatalf("unexpected object at transaction position %d", i)
			}
		}
		edge := committed.LinkResults[0].Instance
		for direction, id := range map[string]string{"out": edge.SourceID, "in": edge.TargetID} {
			var page struct{ Data []c.LinkInstance }
			admin.request("GET", s.dataURL+"/data/links/"+edge.LinkID+"/instances?limit=2&direction="+direction+"&instanceId="+id, nil, nil, 200, &page)
			if len(page.Data) != 1 || page.Data[0].ID != edge.ID || page.Data[0].SourceID != edge.SourceID || page.Data[0].TargetID != edge.TargetID {
				t.Fatalf("unexpected %s edge after reopen", direction)
			}
		}
		s.checkWrites(t, source.Definition.ID, target.Definition.ID, link.Definition.ID, 1)
		s.event(t, &admin, committed.Results[0], stage, eventID, "succeeded")
		s.checkJob(t, &admin, eventID, fn.Definition, "succeeded")
	})
}

type allPGTargets struct {
	metadata, data, execution, opa string
}

// Validate all destinations before opening even the first connection.
// The fixed, distinct database names also rule out reusing a service DSN.
func (p allPGTargets) validate(t *testing.T) {
	t.Helper()
	for service, dsn := range map[string]string{"metadata": p.metadata, "data": p.data, "execution": p.execution} {
		u, err := url.Parse(dsn)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.User.Username() == "" ||
			!metadataProcessAddress(u.Host) || u.Path != "/security_allpg_"+service || u.RawPath != "" ||
			u.RawQuery != "sslmode=disable" || u.Fragment != "" {
			t.Fatalf("expected an explicit loopback PostgreSQL URL for security_allpg_%s with sslmode=disable", service)
		}
	}
	u, err := url.Parse(p.opa)
	if err != nil || u.Scheme != "http" || !metadataProcessAddress(u.Host) || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("expected a loopback ONTOLOGY_TEST_OPA_URL")
	}
}

type allPGServices struct {
	me, de, ee                *storage.Engine
	metaURL, dataURL, execURL string
	dataConfig                data.Config
	execConfig                execution.Config
}

func (p allPGTargets) start(t *testing.T, admin *executionHTTP, tenant string, first bool) *allPGServices {
	t.Helper()
	ctx := t.Context()
	open := func(service, dsn string) *storage.Engine {
		t.Helper()
		cfg := storage.Config{Driver: "postgresql", DSN: dsn, MaxOpen: 8, MaxIdle: 3}
		var engine *storage.Engine
		var err error
		if service == "execution" {
			engine, err = execution.OpenDatabase(ctx, cfg)
		} else {
			registry := storage.NewRegistry()
			register := postgresql.Register
			if service == "data" {
				register = postgresql.RegisterDynamicSchema
			}
			if err = register(registry); err == nil {
				engine, err = registry.Open(ctx, cfg)
			}
		}
		if err != nil {
			t.Fatalf("open isolated %s PostgreSQL pool: %T", service, err)
		}
		t.Cleanup(func() {
			if err := engine.Close(); err != nil {
				t.Errorf("close %s pool: %T", service, err)
			}
		})
		if first {
			const empty = `SELECT current_database()::text=$1
				AND NOT EXISTS (SELECT FROM pg_namespace WHERE nspname NOT IN ('public','information_schema') AND nspname !~ '^pg_')
				AND NOT EXISTS (SELECT FROM pg_class WHERE relnamespace='public'::regnamespace)
				AND NOT EXISTS (SELECT FROM pg_proc WHERE pronamespace='public'::regnamespace)
				AND NOT EXISTS (SELECT FROM pg_type WHERE typnamespace='public'::regnamespace)`
			var ok bool
			if err := engine.DB().QueryRowContext(ctx, empty, "security_allpg_"+service).Scan(&ok); err != nil || !ok {
				t.Fatalf("expected a new empty %s database, refusing migration", service)
			}
		}
		return engine
	}
	s := &allPGServices{me: open("metadata", p.metadata), de: open("data", p.data), ee: open("execution", p.execution)}
	if first {
		// Match the two service migration entry points, including their
		// transactional initialization hooks. Never migrate on reopen.
		migrations := append(append([]storage.Migration{}, metadata.PostgreSQLMigrations...), identity.PostgreSQLMigrations...)
		if err := postgresql.MigrateWithSetup(ctx, s.me, "metadata", migrations, func(tx *sql.Tx, applied map[string]bool) error {
			return identity.InitializePostgreSQL(ctx, tx, applied)
		}); err != nil {
			t.Fatalf("migrate Metadata: %T", err)
		}
		if err := postgresql.MigrateWithSetup(ctx, s.de, "data", data.PostgreSQLMigrations, func(tx *sql.Tx, _ map[string]bool) error {
			return data.CheckPostgreSQLMigration(ctx, tx)
		}); err != nil {
			t.Fatalf("migrate Data: %T", err)
		}
		if err := execution.MigrateDatabase(ctx, s.ee); err != nil {
			t.Fatalf("migrate Execution: %T", err)
		}
	}

	roots := x509.NewCertPool()
	server := func(mux *http.ServeMux) string {
		srv := httptest.NewTLSServer(mux)
		t.Cleanup(srv.Close)
		roots.AddCert(srv.Certificate())
		return srv.URL
	}
	metaMux, dataMux, execMux := http.NewServeMux(), http.NewServeMux(), http.NewServeMux()
	s.metaURL, s.dataURL, s.execURL = server(metaMux), server(dataMux), server(execMux)
	client := &http.Client{
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(client.CloseIdleConnections)
	admin.t, admin.client = t, client
	accounts := identity.NewDatabaseStore(s.me, &platform.OPAAuthorizer{URL: p.opa, Client: client}, executionOrigin)
	checker := &platform.RemoteSessionChecker{URL: s.metaURL, ServiceToken: serviceToken, Client: client}
	auth := &platform.RemoteAuthorizer{URL: s.metaURL, ServiceToken: serviceToken, Client: client}
	s.dataConfig = data.Config{Engine: s.de, MetadataURL: s.metaURL, ExecutionURL: s.execURL,
		ServiceToken: serviceToken, CursorSecret: cursorSecret, HTTPClient: client, SessionChecker: checker, Authorizer: auth}
	s.execConfig = execution.Config{ExternalWorkers: true, MaxConcurrent: 1, Runner: allPGLengthRunner{},
		Store: execution.NewSQLStore(s.ee), SessionChecker: checker, Authorizer: auth, ServiceToken: serviceToken,
		Metadata:         &execution.RemoteMetadata{URL: s.metaURL, ServiceToken: serviceToken, Client: client},
		DataTransactions: &execution.RemoteDataTransactions{URL: s.dataURL, ServiceToken: serviceToken, Client: client}}
	dataMux.Handle("/", platform.ProtectSessionRoutes(serviceToken, false, checker, data.NewHandler(s.dataConfig)))
	execMux.Handle("/", platform.ProtectSessionRoutes(serviceToken, false, checker, execution.NewHandler(s.execConfig)))
	routes := http.NewServeMux()
	routes.Handle("/metadata/auth/", accounts.NewHandler())
	routes.Handle("POST /internal/identity/session", allPGAuthority(accounts.CheckSession))
	routes.Handle("POST /internal/authorization/decision", allPGAuthority(func(ctx context.Context, check c.AuthorizationCheck) (c.Decision, error) {
		return accounts.Authorize(ctx, check.Principal, check.Request)
	}))
	routes.Handle("/", metadata.NewHandler(metadata.Config{Engine: s.me, Authorizer: accounts,
		CallablePolicyReferences: accounts, SessionChecker: accounts, DataURL: s.dataURL, ExecutionURL: s.execURL,
		ServiceToken: serviceToken, HTTPClient: client}))
	metaMux.Handle("/", platform.ProtectSessionRoutes(serviceToken, true, accounts, routes))
	for _, base := range []string{s.metaURL, s.dataURL, s.execURL} {
		admin.request("GET", base+"/readyz", nil, nil, 200, nil)
	}
	if first {
		login := c.LoginRequest{Tenant: tenant, Username: "admin", Password: rand.Text()}
		if err := accounts.Bootstrap(ctx, tenant, login.Username, login.Password); err != nil {
			t.Fatalf("bootstrap isolated administrator: %T", err)
		}
		var session c.Session
		headers := admin.request("POST", s.metaURL+"/metadata/auth/login", login, nil, 200, &session)
		response := http.Response{Header: headers}
		admin.cookies, admin.csrf = response.Cookies(), session.CSRFToken
	}
	return s
}

func allPGAuthority[In, Out any](call func(context.Context, In) (Out, error)) http.Handler {
	return executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var input In
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			platform.WriteError(w, 400, "invalid_json", "无效请求")
			return
		}
		result, err := call(r.Context(), input)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	})
}

// Implements the executionLengthFunction contract without executing source.
type allPGLengthRunner struct{}

func (allPGLengthRunner) Ready(context.Context) (string, error) { return "fixture-length", nil }

func (allPGLengthRunner) Run(_ context.Context, _ *c.ScriptRuntime, input map[string]json.RawMessage, _ string) (map[string]json.RawMessage, error) {
	var value string
	if err := json.Unmarshal(input["正文"], &value); err != nil {
		return nil, err
	}
	return map[string]json.RawMessage{"字符数": raw(strconv.Itoa(utf8.RuneCountInString(value)))}, nil
}

func (s *allPGServices) startWorkers(t *testing.T, execute bool) {
	var workers sync.WaitGroup
	// t.Context is canceled before cleanup. Join before closing HTTP or SQL.
	ctx := t.Context()
	t.Cleanup(workers.Wait)
	workers.Go(func() { data.RunLifecycleComputeWorker(ctx, s.dataConfig) })
	if execute {
		workers.Go(func() {
			if err := execution.RunWorker(ctx, s.execConfig); err != nil {
				t.Errorf("Execution worker: %T", err)
			}
		})
	}
}

// Read-only probes on these exclusive databases catch orphan rows that
// navigation from a rolled-back endpoint could never expose.
func (s *allPGServices) checkWrites(t *testing.T, source, target, link string, committed int) {
	t.Helper()
	for _, model := range []struct{ prefix, id string }{{"af_s_", source}, {"af_s_", target}, {"af_l_", link}} {
		sum := sha256.Sum256(raw(model.id))
		table := fmt.Sprintf("%s%x", model.prefix, sum[:16])
		allPGCount(t, s.de, committed, "SELECT count(*) FROM public."+table)
	}
	allPGCount(t, s.de, 1+committed, "SELECT count(*) FROM af_data_transaction_receipts")
	allPGCount(t, s.de, 2*committed, "SELECT count(*) FROM af_data_record_history")
	allPGCount(t, s.de, 4*committed, "SELECT count(*) FROM af_data_outbox")
	allPGCount(t, s.de, 2*committed, "SELECT count(*) FROM af_data_outbox WHERE event_type='instance.created'")
	allPGCount(t, s.de, committed, "SELECT count(*) FROM af_data_outbox WHERE event_type='link.created' AND schema_id=$1", link)
	allPGCount(t, s.de, committed, "SELECT count(*) FROM af_data_record_lifecycle_runs")
	allPGCount(t, s.de, committed, "SELECT count(*) FROM af_data_lifecycle_computations")
	if committed == 0 {
		allPGCount(t, s.ee, 0, "SELECT count(*) FROM af_execution_invocations")
	}
}

func allPGCount(t *testing.T, engine *storage.Engine, want int, query string, args ...any) {
	t.Helper()
	var got int
	if err := engine.DB().QueryRowContext(t.Context(), query, args...).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d want %d (%T)", query, got, want, err)
	}
}

func (s *allPGServices) event(t *testing.T, admin *executionHTTP, row c.WriteResult, stage, id, want string) string {
	t.Helper()
	path := s.dataURL + "/data/schemas/" + row.SchemaID + "/instances/" + row.ID + "/lifecycle?includeLinkEvents=true"
	deadline := time.Now().Add(30 * time.Second)
	for {
		var view c.RecordLifecycle
		admin.request("GET", path, nil, nil, 200, &view)
		if view.StageID != stage || len(view.History) != 1 {
			t.Fatal("expected one committed event on the source record")
		}
		run := view.History[0]
		if run.ID == "" || id != "" && run.ID != id || run.EventType != c.LifecycleLinkCreated || run.To != stage || run.Compute == nil {
			t.Fatal("unexpected link event or missing computation")
		}
		if run.Compute.Status == want {
			if want != "pending" && run.Compute.InvocationID != run.ID {
				t.Fatal("event and invocation identities differ")
			}
			return run.ID
		}
		if run.Compute.Status == "failed" || time.Now().After(deadline) {
			t.Fatalf("link computation got %s (%s), want %s", run.Compute.Status, run.Compute.FailureCode, want)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (s *allPGServices) checkJob(t *testing.T, admin *executionHTTP, id string, fn c.Definition, want string) {
	t.Helper()
	status := http.StatusOK
	if want == "queued" {
		status = http.StatusAccepted
	}
	var got c.Invocation
	admin.request("GET", s.execURL+"/execution/invocations/"+id, nil, nil, status, &got)
	if got.ID != id || got.DefinitionID != fn.ID || got.Status != want || got.Error != nil {
		t.Fatalf("expected %s invocation bound to the original function and event", want)
	}
	if want == "succeeded" && (got.Attempt != 1 || string(got.Output[fn.Function.Output[0].ID]) != string(raw("4"))) {
		t.Fatal("expected one execution with the length of the source title")
	}
	allPGCount(t, s.ee, 1, "SELECT count(*) FROM af_execution_invocations")
	allPGCount(t, s.ee, 1, `SELECT count(*) FROM af_execution_invocations
		WHERE tenant_id=$1 AND id=$2 AND request_key=$3 AND status=$4`, fn.TenantID, id, "lifecycle/"+id, want)
}
