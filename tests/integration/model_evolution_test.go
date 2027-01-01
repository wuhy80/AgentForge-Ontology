package integration_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
	metadata "github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

type lifecycleFixtureRunner struct {
	started chan struct{}
	release chan struct{}
}

type lifecycleFixtureStore struct {
	*execution.SQLStore
	beforeClaim, releaseClaim chan struct{}
}

type lifecycleFixtureMetadata struct {
	*execution.RemoteMetadata
	target       atomic.Pointer[string]
	read, resume chan struct{}
}

func (m *lifecycleFixtureMetadata) Current(ctx context.Context, tenant, id string) (c.CurrentDefinition, error) {
	definition, err := m.RemoteMetadata.Current(ctx, tenant, id)
	if target := m.target.Load(); err == nil && target != nil && *target == id && m.target.CompareAndSwap(target, nil) {
		close(m.read)
		select {
		case <-m.resume:
		case <-ctx.Done():
			return c.CurrentDefinition{}, ctx.Err()
		}
	}
	return definition, err
}

const lateLifecycleClaimKey = "late-lifecycle-claim"
const lostDraftFinishKey = "lost-draft-finish"
const lostCurrentFinishKey = "lost-current-finish"

func (s lifecycleFixtureStore) Claim(ctx context.Context, record execution.Record) (bool, error) {
	if record.RequestKey == lateLifecycleClaimKey {
		close(s.beforeClaim)
		select {
		case <-s.releaseClaim:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return s.SQLStore.Claim(ctx, record)
}

func (s lifecycleFixtureStore) Finish(ctx context.Context, record execution.Record) (bool, error) {
	if record.RequestKey == lostDraftFinishKey || record.RequestKey == lostCurrentFinishKey {
		return false, errors.New("simulated loss of API before terminal persistence")
	}
	return s.SQLStore.Finish(ctx, record)
}

func (r lifecycleFixtureRunner) Ready(context.Context) (string, error) { return "fixture-image", nil }

func (r lifecycleFixtureRunner) Run(ctx context.Context, _ *c.ScriptRuntime, _ map[string]json.RawMessage, _ string) (map[string]json.RawMessage, error) {
	r.started <- struct{}{}
	select {
	case <-r.release:
		return map[string]json.RawMessage{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Public TLS/Cookie/CSRF requests exercise the definition coordinator and actual
// typed MySQL tables; direct SQL is confined to fixture setup and cleanup.
func TestModelEvolutionSessionsAndOPAEndToEnd(t *testing.T) {
	mdsn, ddsn, opa := os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"), os.Getenv("ONTOLOGY_TEST_OPA_URL")
	if mdsn == "" || ddsn == "" || opa == "" {
		t.Skip("set isolated ONTOLOGY_TEST_METADATA_DSN, ONTOLOGY_TEST_DATA_DSN and ONTOLOGY_TEST_OPA_URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	open := func(dsn string) *storage.Engine {
		engine, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn, MaxOpen: 12, MaxIdle: 3})
		if err != nil {
			t.Fatal("open isolated model evolution database")
		}
		t.Cleanup(func() { _ = engine.Close() })
		return engine
	}
	me, de := open(mdsn), open(ddsn)
	var execStore *execution.SQLStore
	if dsn := os.Getenv("ONTOLOGY_TEST_EXECUTION_DSN"); dsn != "" {
		engine := open(dsn)
		if err := storage.Migrate(ctx, engine.DB(), "execution", execution.Migrations); err != nil {
			t.Fatal("explicit execution fixture migration")
		}
		execStore = &execution.SQLStore{DB: engine.DB()}
	}
	if err := storage.Migrate(ctx, me.DB(), "metadata", append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)); err != nil {
		t.Fatal("explicit metadata fixture migration")
	}
	if err := storage.Migrate(ctx, de.DB(), "data", data.Migrations); err != nil {
		t.Fatal("explicit data fixture migration")
	}
	tenant, foreign := "model-evolution-"+c.NewID(), "model-evolution-foreign-"+c.NewID()
	t.Cleanup(func() {
		if execStore != nil {
			if _, err := execStore.DB.Exec("DELETE FROM af_execution_invocations WHERE tenant_id=?", tenant); err != nil {
				t.Error("clean isolated execution fixture")
			}
			if _, err := execStore.DB.Exec("DELETE FROM af_execution_job_admissions WHERE tenant_id=?", tenant); err != nil {
				t.Error("clean isolated execution admissions")
			}
		}
		for _, id := range []string{tenant, foreign} {
			cleanupOntologyTenant(t, me, de, id)
			for _, table := range []string{"af_identity_user_group_members", "af_identity_user_groups", "af_identity_sessions", "af_identity_audit", "af_identity_users", "af_identity_roles", "af_identity_tenants"} {
				if _, err := me.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", id); err != nil {
					t.Error("clean isolated model evolution identity")
				}
			}
		}
	})
	const password = "ModelEvolutionFixture!2026"
	accounts := identity.NewStore(me.DB(), &platform.OPAAuthorizer{URL: opa}, publicSecurityOrigin)
	accounts.SharedGroupMentionAccounts = true
	for _, id := range []string{tenant, foreign} {
		if err := accounts.Bootstrap(ctx, id, "admin", password); err != nil {
			t.Fatal("bootstrap isolated model evolution tenant")
		}
	}
	metaMux := http.NewServeMux()
	metaServer := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, true, accounts, metaMux))
	t.Cleanup(metaServer.Close)
	checker := &platform.RemoteSessionChecker{URL: metaServer.URL, ServiceToken: serviceToken, Client: metaServer.Client()}
	authorizer := &platform.RemoteAuthorizer{URL: metaServer.URL, ServiceToken: serviceToken, Client: metaServer.Client()}
	semanticFixture := newSemanticInferenceFixture(t)
	dataConfig := data.Config{Engine: de, Authorizer: authorizer, SessionChecker: checker, MetadataURL: metaServer.URL, ServiceToken: serviceToken, CursorSecret: cursorSecret, HTTPClient: metaServer.Client(), Semantic: semanticFixture.config}
	dataConfig.ImportAndSnapshotTenantID = tenant
	var mappedSource *c.DataSourceInput
	var postgresSource *c.DataSourceInput
	csvDSN := os.Getenv("ONTOLOGY_TEST_CSV_SOURCE_DSN")
	var csvSource *c.DataSourceInput
	if csvDSN != "" {
		csvSource = csvImportSource(t, csvDSN)
	}
	sharedCSVDSN := os.Getenv("ONTOLOGY_TEST_SHARED_CSV_SOURCE_DSN")
	var sharedCSVSource *c.DataSourceInput
	if sharedCSVDSN != "" {
		sharedCSVSource = csvImportSource(t, sharedCSVDSN)
		sharedCSVSource.TenantIsolation, sharedCSVSource.Name = "column", "共享 CSV 导入来源"
	}
	crossLinkDSN := os.Getenv("ONTOLOGY_TEST_CROSS_LINK_PG_DSN")
	sourceDSN, err := mysql.ParseDSN(ddsn)
	if err != nil {
		t.Fatal("invalid isolated Data DSN")
	}
	host, portText, _ := net.SplitHostPort(sourceDSN.Addr)
	if host == "127.0.0.1" {
		port, err := strconv.Atoi(portText)
		if err != nil {
			t.Fatal("invalid isolated Data port")
		}
		ports := portText
		if csvSource != nil && csvSource.Port != port {
			ports += "," + strconv.Itoa(csvSource.Port)
		}
		if sharedCSVSource != nil && sharedCSVSource.Port != port && (csvSource == nil || sharedCSVSource.Port != csvSource.Port) {
			ports += "," + strconv.Itoa(sharedCSVSource.Port)
		}
		if crossLinkDSN != "" {
			postgresSource = crossLinkPostgresSource(t, crossLinkDSN)
			ports += "," + strconv.Itoa(postgresSource.Port)
		}
		dataConfig.SourceNetworkPolicy, err = data.ParseSourceNetworkPolicy(`[{"cidr":"127.0.0.1/32","ports":[` + ports + `],"allowInsecureTLS":true}]`)
		if err != nil {
			t.Fatal(err)
		}
		dataConfig.DataSourceKey = cursorSecret
		mappedSource = &c.DataSourceInput{Name: "映射关系隔离来源", Driver: "mysql", Host: host, Port: port, Database: sourceDSN.DBName,
			Username: sourceDSN.User, Password: &sourceDSN.Passwd, TLSMode: "disable", TenantIsolation: "column", Enabled: true}
	}
	dataServer := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, false, checker, data.NewHandler(dataConfig)))
	t.Cleanup(dataServer.Close)
	metaMux.Handle("/metadata/auth/", accounts.NewHandler())
	metaMux.Handle("/metadata/admin/", accounts.NewHandler())
	metaMux.Handle("POST /internal/identity/approval-candidates", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var input c.ApprovalCandidateRequest
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			platform.WriteError(w, 400, "invalid_json", "无效请求")
			return
		}
		result, err := accounts.ResolveApprovalCandidates(r.Context(), input)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	}))
	metaMux.Handle("POST /internal/identity/mention-targets", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var input c.MentionTargetCheck
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			platform.WriteError(w, 400, "invalid_json", "无效请求")
			return
		}
		if err := accounts.ValidateMentionTargets(r.Context(), input); err != nil {
			identity.WriteError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	metaMux.Handle("POST /internal/identity/session", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var input c.SessionCheck
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			platform.WriteError(w, 400, "invalid_json", "无效请求")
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
			platform.WriteError(w, 400, "invalid_json", "无效请求")
			return
		}
		result, err := accounts.Authorize(r.Context(), input.Principal, input.Request)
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
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	executionURL := ""
	runner := lifecycleFixtureRunner{started: make(chan struct{}, 2), release: make(chan struct{})}
	claimStore := lifecycleFixtureStore{execStore, make(chan struct{}), make(chan struct{})}
	execMetadata := &lifecycleFixtureMetadata{
		RemoteMetadata: &execution.RemoteMetadata{URL: metaServer.URL, ServiceToken: serviceToken, Client: metaServer.Client()},
		read:           make(chan struct{}), resume: make(chan struct{}),
	}
	execConfig := execution.Config{Store: claimStore, ServiceToken: serviceToken, Runner: runner, Authorizer: authorizer, SessionChecker: checker, Metadata: execMetadata}
	if execStore != nil {
		workerCtx, stopWorker := context.WithCancel(ctx)
		defer stopWorker()
		execConfig.WorkerContext = workerCtx
		app := execution.NewHandler(execConfig)
		server := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, false, checker, app))
		t.Cleanup(server.Close)
		roots.AddCert(server.Certificate())
		executionURL = server.URL
	}
	draftImpact := &draftImpactTransport{RoundTripper: transport, checked: make(chan struct{}), resume: make(chan struct{})}
	familyReceipts := &familyReceiptTransport{RoundTripper: draftImpact}
	mappedFulltextReceipts := &mappedFulltextReceiptTransport{RoundTripper: familyReceipts}
	metadataClient := &http.Client{Transport: mappedFulltextReceipts, Timeout: client.Timeout}
	helpFixture := newHelpInferenceFixture(t)
	schemaAI, suggestionCalls := newSchemaAssistantFixture(t)
	metaMux.Handle("/", metadata.NewHandler(metadata.Config{Engine: me, Authorizer: accounts, SessionChecker: accounts, CallablePolicyReferences: accounts, DataURL: dataServer.URL, ExecutionURL: executionURL, ServiceToken: serviceToken, HTTPClient: metadataClient, Help: helpFixture.service, SchemaAI: schemaAI}))
	login := func(id, username string) *publicSecurityHTTP {
		browser := &publicSecurityHTTP{t: t, client: client}
		var session c.Session
		headers := browser.request("POST", metaServer.URL+"/metadata/auth/login", c.LoginRequest{Tenant: id, Username: username, Password: password}, nil, 200, &session)
		response := http.Response{Header: headers}
		browser.cookies, browser.csrf = response.Cookies(), session.CSRFToken
		return browser
	}
	admin, outsider := login(tenant, "admin"), login(foreign, "admin")
	var category, group c.Organization
	admin.request("POST", metaServer.URL+"/metadata/categories", map[string]string{"name": "模型演进"}, nil, 201, &category)
	admin.request("POST", metaServer.URL+"/metadata/groups", map[string]string{"name": "隔离验收", "categoryId": category.ID}, nil, 201, &group)
	var emptyCategory, emptyGroup c.Organization
	categoriesPath, groupsPath := metaServer.URL+"/metadata/categories", metaServer.URL+"/metadata/groups"
	admin.request("POST", categoriesPath, map[string]string{"name": "Disposable category"}, nil, 201, &emptyCategory)
	admin.request("POST", groupsPath, map[string]string{"name": "Disposable group", "categoryId": emptyCategory.ID}, nil, 201, &emptyGroup)
	categoryDelete := categoriesPath + "/" + emptyCategory.ID + "?previousName=Disposable%20category"
	groupDelete := groupsPath + "/" + emptyGroup.ID + "?previousName=Disposable%20group"
	admin.request("DELETE", categoryDelete, nil, nil, 409, nil)
	outsider.request("DELETE", groupDelete, nil, nil, 404, nil)
	admin.request("DELETE", groupsPath+"/"+emptyGroup.ID+"?previousName=stale", nil, nil, 409, nil)
	admin.request("DELETE", groupDelete, nil, nil, 204, nil)
	admin.request("DELETE", groupDelete, nil, nil, 404, nil)
	admin.request("DELETE", categoryDelete, nil, nil, 204, nil)
	definitionURL := func(id string) string { return metaServer.URL + "/metadata/definitions/" + id }
	publish := func(d c.Definition) c.CurrentDefinition {
		if d.CategoryID == "" && d.GroupID == "" {
			d.CategoryID, d.GroupID = category.ID, group.ID
		}
		var draft, current c.CurrentDefinition
		headers := admin.request("POST", metaServer.URL+"/metadata/definitions", d, nil, 201, &draft)
		admin.request("POST", definitionURL(draft.Definition.ID)+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin.request("GET", definitionURL(draft.Definition.ID), nil, nil, 200, &current)
		return current
	}
	t.Run("SchemaAssistant", func(t *testing.T) {
		editor := *admin
		editor.t = t
		editor.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{
			Username: "schema-visitor", Password: password, DisplayName: "无定义编辑权限", Enabled: true,
		}, nil, 201, nil)
		visitor := login(tenant, "schema-visitor")
		visitor.t = t
		verifySchemaAssistant(t, &editor, visitor, metaServer.URL, suggestionCalls, group)
		verifyBundleSuggestions(t, &editor, visitor, metaServer.URL, suggestionCalls, publish)
	})
	t.Run("HelpAssistant", func(t *testing.T) {
		browser := login(tenant, "admin")
		browser.t = t
		verifyHelpAssistant(t, browser, metaServer.URL, helpFixture)
	})
	t.Run("HelpExamples", func(t *testing.T) {
		browser := *admin
		browser.t = t
		verifyHelpExamples(t, ctx, dataConfig, &browser, dataServer.URL, publish)
	})
	t.Run("SemanticSearch", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifySemanticSearch(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish, semanticFixture)
	})
	t.Run("ExternalQueryBinding", func(t *testing.T) {
		client := *admin
		client.t = t
		verifyExternalQueryBinding(t, &client, metaServer.URL, dataServer.URL, publish)
	})
	t.Run("ConcurrentPolicyLifecycle", func(t *testing.T) {
		client := *admin
		client.t = t
		verifyConcurrentPolicyLifecycle(t, ctx, &client, de.DB(), metaServer.URL, dataServer.URL, tenant, publish)
	})
	t.Run("StorageRecovery", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		model := publish(c.Definition{Kind: c.KindSchema, Name: "存储状态核对模型", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: c.NewID(), Name: "名称", DataType: "string"}},
		}})
		query := c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID}, Select: []string{model.Definition.Schema.Properties[0].ID}, Page: c.Page{Limit: 1}}
		client.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{
			Username: "gate-reader", Password: password, DisplayName: "无模型管理授权", Enabled: true,
		}, nil, 201, nil)
		restricted := login(tenant, "gate-reader")
		restricted.t = t
		path := definitionURL(model.Definition.ID) + "/storage-recovery?status=active"
		for _, method := range []string{"GET", "POST"} {
			restricted.request(method, path, nil, map[string]string{"If-Match": `"` + model.ETag + `"`}, 403, nil)
		}
		verifyStorageRecovery(t, ctx, me.DB(), &client, &foreignClient, definitionURL(model.Definition.ID), tenant, model, func(status int) {
			client.request("POST", dataServer.URL+"/data/query", query, nil, status, nil)
		})
		var row c.Instance
		client.request("POST", dataServer.URL+"/data/schemas/"+model.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{query.Select[0]: json.RawMessage(`"node"`)}}, nil, 201, &row)
		link := publish(c.Definition{Kind: c.KindLink, Name: "存储核对关系", Link: &c.Link{
			SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID, ForwardName: "关联", ReverseName: "被关联",
			Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		}})
		query.Via = &c.LinkTraversal{LinkID: link.Definition.ID, Direction: "out", InstanceID: row.ID}
		verifyStorageRecovery(t, ctx, me.DB(), &client, &foreignClient, definitionURL(link.Definition.ID), tenant, link, func(status int) {
			client.request("POST", dataServer.URL+"/data/query", query, nil, status, nil)
		})
	})
	t.Run("CSVImport", func(t *testing.T) {
		verifyModelEvolutionCSVImport(t, ctx, dataConfig, login(tenant, "admin"), login(tenant, "admin"), metaServer.URL, dataServer.URL, publish)
	})
	t.Run("ImportBrowser", func(t *testing.T) {
		if os.Getenv("ONTOLOGY_TEST_IMPORT_BROWSER") != "1" {
			t.Skip("set ONTOLOGY_TEST_IMPORT_BROWSER=1 with a built workbench and Edge")
		}
		client := *admin
		client.t = t
		verifyImportBrowser(t, ctx, dataConfig, &client, accounts, metaServer, dataServer, tenant, password, publish)
	})
	t.Run("ImportEnhancements", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyImportEnhancements(t, ctx, dataConfig, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("XLSXCLI", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_XLSX_CLI_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_XLSX_CLI_PYTHON to the local Python 3.11+ executable")
		}
		client := *admin
		client.t = t
		verifyXLSXCLI(t, ctx, dataConfig, accounts, &client, metaServer, dataServer, tenant, password, publish, python)
	})
	t.Run("OntologyFacts", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_EXPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_EXPORT_PYTHON to the local Python 3.11+ executable")
		}
		client := *admin
		client.t = t
		verifyOntologyFacts(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, category.ID, publish, python)
	})
	t.Run("OntologyImport", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
		}
		client := *admin
		client.t = t
		verifyOntologyImport(t, ctx, accounts, &client, metaServer, tenant, password, publish, python)
	})
	t.Run("OntologyPreflight", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
		}
		client := *admin
		client.t = t
		verifyOntologyPreflight(t, ctx, accounts, &client, metaServer, tenant, password, publish, python)
	})
	// Each selected migration starts up to nine independent CLI sessions.
	// Leave room for setup and other cases under the public 60/minute limit.
	var migrationWindow time.Time
	var migrationCases int
	paceMigration := func() {
		if migrationCases == 6 {
			time.Sleep(time.Until(migrationWindow.Add(time.Minute)))
			migrationCases = 0
		}
		if migrationCases == 0 {
			migrationWindow = time.Now()
		}
		migrationCases++
	}
	t.Run("OntologyMigrate", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
		}
		client := *admin
		client.t = t
		paceMigration()
		verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, 2, enumMigrationFixture)
	})
	t.Run("OntologySchemaMigrate", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
		}
		client := *admin
		client.t = t
		paceMigration()
		verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, 2,
			schemaMigrationFixture(&client, dataServer.URL))
	})
	t.Run("OntologyEnumBindingMigrate", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
		}
		client := *admin
		client.t = t
		paceMigration()
		verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, 4,
			enumBindingMigrationFixture(&client, dataServer.URL))
	})
	for _, tc := range []struct {
		name     string
		abstract bool
	}{{"OntologyInheritanceMigrate", false}, {"OntologyAbstractCreateMigrate", true}} {
		t.Run(tc.name, func(t *testing.T) {
			python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
			if python == "" {
				t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
			}
			client := *admin
			client.t = t
			paceMigration()
			verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, 4,
				inheritanceMigrationFixture(&client, dataServer.URL, tc.abstract))
		})
	}
	for _, tc := range []struct {
		name string
		leaf bool
	}{{"OntologyAbstractStandaloneMigrate", false}, {"OntologyAbstractLeafMigrate", true}} {
		t.Run(tc.name, func(t *testing.T) {
			python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
			if python == "" {
				t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
			}
			client := *admin
			client.t = t
			paceMigration()
			verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, 1,
				abstractStandaloneFixture(&client, dataServer.URL, tc.leaf))
		})
	}
	for _, recovery := range []struct {
		name    string
		prepare bool
	}{{"OntologyFamilyRecoveryMigrate", false}, {"OntologyFamilyPrepareRecoveryMigrate", true}} {
		t.Run(recovery.name, func(t *testing.T) {
			python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
			if python == "" {
				t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
			}
			client := *admin
			client.t = t
			paceMigration()
			verifyOntologyMigration(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, 1,
				inheritedAppendFixture(&client, dataServer.URL, inheritedAppendCase{}), familyReceipts, recovery.prepare)
		})
	}
	for _, tc := range []inheritedAppendCase{
		{name: "OntologyLeafMigrate", leaf: true},
		{name: "OntologyFamilyMigrate"},
		{name: "OntologyAbstractMigrate", abstract: true},
		{name: "OntologyAbstractMiddleMigrate", abstract: true, middle: true},
		{name: "OntologyAbstractEnumMigrate", abstract: true, middle: true, enum: true, newEnum: true},
		{name: "OntologyMiddleMigrate", middle: true},
		{name: "OntologyFamilyEnumMigrate", enum: true},
		{name: "OntologyMiddleNewEnumMigrate", middle: true, enum: true, newEnum: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
			if python == "" {
				t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
			}
			client := *admin
			client.t = t
			paceMigration()
			steps := 1
			if tc.newEnum {
				steps++
			}
			verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, steps,
				inheritedAppendFixture(&client, dataServer.URL, tc))
		})
	}
	for _, tc := range []struct {
		name string
		link c.Link
	}{
		{"OntologyLinkMigrate", c.Link{}},
		{"OntologyPropertyLinkMigrate", c.Link{Properties: ontologyEdgeProperties()}},
		{"OntologyTemporalLinkMigrate", c.Link{Temporal: true, Properties: ontologyEdgeProperties()}},
		{"OntologyOrderedLinkMigrate", c.Link{Ordered: true, Properties: ontologyEdgeProperties()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
			if python == "" {
				t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
			}
			client := *admin
			client.t = t
			paceMigration()
			verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, 2,
				linkMigrationFixture(&client, dataServer, tc.link), "--managed-link", migrationLinkName)
		})
	}
	for _, tc := range []struct {
		name  string
		spec  topologyRelation
		steps int
	}{
		{"OntologyTreeLinkMigrate", topologyRelation{name: "节点树", kind: "tree", cardinality: "1:N"}, 1},
		{"OntologyContextDAGMigrate", topologyRelation{name: "项目依赖", kind: "dag", cardinality: "N:M"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
			if python == "" {
				t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
			}
			client := *admin
			client.t = t
			paceMigration()
			verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, tc.steps,
				topologyMigrationFixture(&client, dataServer.URL, tc.spec), "--managed-link", tc.spec.name)
		})
	}
	t.Run("OntologyCompositionMigrate", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_IMPORT_PYTHON to Python 3.11+ with RDFLib")
		}
		client := *admin
		client.t = t
		paceMigration()
		verifyOntologyMigrate(t, ctx, accounts, &client, metaServer, dataServer, tenant, password, publish, python, 2,
			compositionMigrationFixture(&client, dataServer), "--managed-link", migrationCompositionName)
	})
	t.Run("OntologyExport", func(t *testing.T) {
		python := os.Getenv("ONTOLOGY_TEST_EXPORT_PYTHON")
		if python == "" {
			t.Skip("set ONTOLOGY_TEST_EXPORT_PYTHON to the local Python 3.11+ executable")
		}
		client := *admin
		client.t = t
		verifyOntologyExport(t, ctx, accounts, &client, metaServer, tenant, password, publish, python)
	})
	t.Run("CompositionLinks", func(t *testing.T) {
		client, foreign := *admin, *outsider
		client.t, foreign.t = t, t
		verifyCompositionLinks(t, &client, &foreign, metaServer.URL, dataServer.URL, publish)
	})
	t.Run("CascadeDelete", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyCascadeDelete(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("TemporalLinks", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyTemporalLinks(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("SchemaInheritance", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifySchemaInheritance(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("SchemaFamilyMigration", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifySchemaFamilyMigration(t, ctx, me.DB(), de.DB(), familyReceipts, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("SchemaFamilyMetadata", func(t *testing.T) {
		client := *admin
		client.t = t
		verifySchemaFamilyMetadata(t, ctx, de.DB(), &client, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("SchemaFamilyAlteration", func(t *testing.T) {
		client := *admin
		client.t = t
		verifySchemaFamilyAlteration(t, ctx, de.DB(), familyReceipts, &client, metaServer.URL, dataServer.URL, tenant, publish)
	})
	t.Run("SchemaFamilyRemoval", func(t *testing.T) {
		client := *admin
		client.t = t
		verifySchemaFamilyRemoval(t, ctx, de.DB(), familyReceipts, &client, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("SchemaFamilyCopy", func(t *testing.T) {
		client := *admin
		client.t = t
		verifySchemaFamilyCopy(t, familyReceipts, &client, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("SchemaFamilyAbstract", func(t *testing.T) {
		client := *admin
		client.t = t
		verifySchemaFamilyAbstract(t, familyReceipts, &client, metaServer.URL, dataServer.URL, publish)
	})
	t.Run("SchemaFamilyReparent", func(t *testing.T) {
		client := *admin
		client.t = t
		verifySchemaFamilyReparent(t, ctx, me.DB(), de.DB(), familyReceipts, &client, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("OrderedMembers", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyOrderedMembers(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("FulltextSearch", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyFulltextSearch(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("MappedFulltextSearch", func(t *testing.T) {
		if mappedSource == nil {
			t.Skip("isolated TCP MySQL source required")
		}
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyMappedFulltextSearch(t, ctx, de.DB(), &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, *mappedSource, login, publish)
	})
	t.Run("MappedForwardFulltext", func(t *testing.T) {
		if csvSource == nil || csvSource.Driver != "mysql" {
			t.Skip("isolated MySQL source required")
		}
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyMappedForwardFulltext(t, ctx, dataConfig, me.DB(), mappedFulltextReceipts, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, *csvSource, csvDSN, login, publish)
	})
	t.Run("GroupStageApprovals", func(t *testing.T) {
		client := *admin
		client.t = t
		verifyGroupStageApprovals(t, &client, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("ConditionalLifecycle", func(t *testing.T) {
		client := *admin
		client.t = t
		verifyConditionalLifecycle(t, &client, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("AutomaticApprovalReminders", func(t *testing.T) {
		if os.Getenv("ONTOLOGY_TEST_AUTO_REMINDERS") != "1" {
			t.Skip("set ONTOLOGY_TEST_AUTO_REMINDERS=1 for the minute-based real worker")
		}
		client := *admin
		client.t = t
		verifyAutomaticApprovalReminders(t, &client, de.DB(), dataConfig, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("LinkPropertyPermissions", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyLinkPropertyPermissions(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("RelationCalculation", func(t *testing.T) {
		verifyRelationCalculation(t, admin, outsider, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("MultiHopCalculation", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyMultiHopCalculation(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("RecordHistory", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyRecordHistory(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("QualityCheck", func(t *testing.T) {
		client, foreignClient := *admin, *outsider
		client.t, foreignClient.t = t, t
		verifyDataQuality(t, &client, &foreignClient, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("SavedQuerySnapshot", func(t *testing.T) {
		verifyTeamSnapshot(t, ctx, dataConfig, admin, outsider, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("CSVFieldReplacement", func(t *testing.T) {
		browser := *admin
		browser.t = t
		verifyCSVFieldReplacement(t, ctx, dataConfig, &browser, outsider, metaServer.URL, dataServer.URL, publish)
	})
	t.Run("MappedCSVImport", func(t *testing.T) {
		if csvSource == nil {
			t.Skip("set isolated ONTOLOGY_TEST_CSV_SOURCE_DSN")
		}
		verifyMappedCSVImportSession(t, ctx, dataConfig, login(tenant, "admin"), login(tenant, "admin"), metaServer.URL, dataServer.URL, publish, tenant, *csvSource, csvDSN)
	})
	t.Run("SharedCSVImport", func(t *testing.T) {
		if sharedCSVSource == nil {
			t.Skip("set isolated ONTOLOGY_TEST_SHARED_CSV_SOURCE_DSN")
		}
		verifyMappedCSVImportSession(t, ctx, dataConfig, login(tenant, "admin"), login(tenant, "admin"), metaServer.URL, dataServer.URL, publish, tenant, *sharedCSVSource, sharedCSVDSN)
	})
	t.Run("MultiSourceCSVImport", func(t *testing.T) {
		if csvSource == nil || sharedCSVSource == nil {
			t.Skip("set both isolated CSV source DSNs")
		}
		first := publishCSVImportSource(t, ctx, dataConfig, admin, dataServer.URL, publish, tenant, *csvSource, csvDSN)
		second := publishCSVImportSource(t, ctx, dataConfig, admin, dataServer.URL, publish, tenant, *sharedCSVSource, sharedCSVDSN)
		managed := publish(c.Definition{Kind: c.KindSchema, Name: "CSV multi source fixture", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: c.NewID(), Name: "Title", DataType: "string", Required: true}}}})
		verifyMultiSourceCSV(t, ctx, dataConfig, admin, dataServer.URL, managed, first, second)
	})
	t.Run("SavedQueryEnumAdmission", func(t *testing.T) {
		client := *admin
		client.t = t
		verifySavedQueryEnumAdmission(t, ctx, &client, me.DB(), de.DB(), metaServer.URL, dataServer.URL, tenant, publish)
	})
	t.Run("DefinitionStableID", func(t *testing.T) {
		client := *admin
		client.t = t
		verifyDefinitionStableID(t, ctx, &client, me.DB(), metaServer.URL, tenant, publish)
	})
	t.Run("VirtualCalculation", func(t *testing.T) {
		base, quantity, total, stored := c.NewID(), c.NewID(), c.NewID(), c.NewID()
		model := publish(c.Definition{Kind: c.KindSchema, Name: "Virtual calculation fixture", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
				{ID: stored, Name: "存储合计", DataType: "decimal", Precision: 38, Scale: 2, ReadOnly: true, Nullable: true,
					Calculation: &c.Calculation{Strategy: "stored_sync", Expression: c.CalculationExpression{Op: "multiply",
						Args: []c.CalculationField{{FieldID: base}, {FieldID: quantity}}}}},
				{ID: base, Name: "单价", DataType: "decimal", Precision: 18, Scale: 3},
				{ID: quantity, Name: "数量", DataType: "int64"},
				{ID: total, Name: "合计", DataType: "decimal", Precision: 18, Scale: 2, ReadOnly: true, Nullable: true,
					Calculation: &c.Calculation{Strategy: "virtual", Expression: c.CalculationExpression{Op: "multiply",
						Args: []c.CalculationField{{FieldID: base}, {FieldID: quantity}}}}},
			},
		}})
		instances := dataServer.URL + "/data/schemas/" + model.Definition.ID + "/instances"
		var row c.Instance
		admin.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{base: json.RawMessage(`"0.335"`), quantity: json.RawMessage(`"3"`)}}, nil, 201, &row)
		admin.request("GET", instances+"/"+row.ID, nil, nil, 200, &row)
		if string(row.Values[total]) != `"1.01"` || string(row.Values[stored]) != `"1.01"` {
			t.Fatalf("unexpected calculated result: %s", row.Values[total])
		}
	})
	t.Run("FieldAlteration", func(t *testing.T) {
		browser := *admin
		browser.t = t
		note, old := c.NewID(), c.NewID()
		model := publish(c.Definition{Kind: c.KindSchema, Name: "字段迁移联调", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: note, Name: "说明", DataType: "string"}, {ID: old, Name: "旧编码", DataType: "string", Nullable: true}}}})
		def := definitionURL(model.Definition.ID)
		collection := dataServer.URL + "/data/schemas/" + model.Definition.ID + "/instances"
		var row c.Instance
		browser.request("POST", collection, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{note: json.RawMessage(`"保留"`), old: json.RawMessage(`"旧值"`)}}, nil, 201, &row)
		path := collection + "/" + row.ID
		priorTag := row.ETag
		apply := func() {
			t.Helper()
			draft := browser.request("PUT", def+"/draft", model.Definition, map[string]string{"If-Match": `"` + model.ETag + `"`}, 200, nil)
			match := map[string]string{"If-Match": draft.Get("ETag")}
			browser.request("POST", def+"/preview", nil, match, 200, nil)
			if len(model.Definition.Schema.DroppedFieldIDs) > 0 {
				// A consumer can still bind the retired field after preview.
				queries := dataServer.URL + "/data/saved-queries"
				var saved c.SavedQuery
				browser.request("POST", queries, c.SavedQueryInput{Name: "暂存旧字段", Source: c.SavedQuerySource{Kind: "visual"}, Query: c.QuerySpec{
					From: c.Source{SchemaID: model.Definition.ID}, Select: []string{old}, Page: c.Page{Limit: 1}}}, nil, 201, &saved)
				browser.request("POST", def+"/publish", nil, match, 422, nil)
				browser.request("DELETE", queries+"/"+saved.ID, nil, map[string]string{"If-Match": `"` + saved.ETag + `"`}, 204, nil)
			}
			browser.request("POST", def+"/publish", nil, match, 200, nil)
			model = c.CurrentDefinition{}
			browser.request("GET", def, nil, nil, 200, &model)
		}
		model.Definition.Schema.Properties[1].Deprecated = true
		apply()
		model.Definition.Schema.Properties = model.Definition.Schema.Properties[:1]
		model.Definition.Schema.DroppedFieldIDs = []string{old}
		model.Definition.Schema.Properties[0].DataType = "text"
		apply()
		row = c.Instance{}
		browser.request("GET", path, nil, nil, 200, &row)
		if row.ETag == priorTag || len(row.Values) != 1 || string(row.Values[note]) != `"保留"` || model.Definition.Schema.Properties[0].DataType != "text" {
			t.Fatal("published migration lost value, ID or concurrency boundary")
		}
		browser.request("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{note: json.RawMessage(`"过期"`)}}, map[string]string{"If-Match": `"` + priorTag + `"`}, 412, nil)
		browser.request("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{old: json.RawMessage(`"过期"`)}}, map[string]string{"If-Match": `"` + row.ETag + `"`}, 422, nil)
	})
	t.Run("CrossModelPath", func(t *testing.T) {
		verifyCrossModelPath(t, admin, outsider, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("ContextTopology", func(t *testing.T) {
		verifyContextTopology(t, admin, outsider, metaServer.URL, dataServer.URL, tenant, password, login, publish)
	})
	t.Run("ManagedLinkTopology", func(t *testing.T) {
		field := c.NewID()
		model := publish(c.Definition{Kind: c.KindSchema, Name: "Topology nodes", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "Title", DataType: "string"}},
		}})
		link := publish(c.Definition{Kind: c.KindLink, Name: "Topology tree", Link: &c.Link{
			SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID, Topology: "tree",
			ForwardName: "Children", ReverseName: "Parent", Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		}})
		instances := dataServer.URL + "/data/schemas/" + model.Definition.ID + "/instances"
		var parent, child c.Instance
		for _, out := range []*c.Instance{&parent, &child} {
			admin.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(),
				Values: map[string]json.RawMessage{field: json.RawMessage(`"node"`)}}, nil, 201, out)
		}
		path := dataServer.URL + "/data/links/" + link.Definition.ID + "/instances"
		admin.request("POST", path, c.LinkWriteRequest{SourceID: parent.ID, TargetID: child.ID}, nil, 201, nil)
		var blocked c.Error
		admin.request("POST", path, c.LinkWriteRequest{SourceID: child.ID, TargetID: parent.ID}, nil, 409, &blocked)
		if blocked.Code != "link_topology_conflict" {
			t.Fatalf("cycle returned %s", blocked.Code)
		}
		var graph c.LinkNeighborhood
		admin.request("GET", dataServer.URL+"/data/links/"+link.Definition.ID+"/neighborhood?direction=in&depth=2&limit=10&instanceId="+child.ID,
			nil, nil, 200, &graph)
		if len(graph.Nodes) != 2 || graph.Nodes[1].ID != parent.ID || graph.Nodes[1].Depth != 1 || len(graph.Edges) != 1 || graph.Edges[0].SourceID != parent.ID {
			t.Fatalf("unexpected ancestor graph: %+v", graph)
		}
		extra := publish(c.Definition{Kind: c.KindLink, Name: "Topology outline", Link: &c.Link{
			SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID, Topology: "dag",
			ForwardName: "Branches", ReverseName: "Origins", Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		}})
		var directory struct {
			Data []struct {
				Direction string `json:"direction"`
				Topology  string `json:"topology"`
			} `json:"data"`
		}
		admin.request("GET", metaServer.URL+"/metadata/schemas/"+model.Definition.ID+"/links", nil, nil, 200, &directory)
		kinds := map[string]int{}
		for _, item := range directory.Data {
			kinds[item.Direction+"/"+item.Topology]++
		}
		for _, key := range []string{"out/tree", "in/tree", "out/dag", "in/dag"} {
			if kinds[key] != 1 {
				t.Fatal("missing hierarchy type in the authorized relationship directory")
			}
		}
		var leaf c.Instance
		admin.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(),
			Values: map[string]json.RawMessage{field: json.RawMessage(`"leaf"`)}}, nil, 201, &leaf)
		admin.request("POST", dataServer.URL+"/data/links/"+extra.Definition.ID+"/instances", c.LinkWriteRequest{SourceID: child.ID, TargetID: leaf.ID}, nil, 201, nil)
		merged := dataServer.URL + "/data/links/" + link.Definition.ID + "/neighborhood?direction=out&depth=2&limit=10&instanceId=" + parent.ID + "&additionalLinkId=" + extra.Definition.ID
		admin.request("GET", merged, nil, nil, 200, &graph)
		if len(graph.Nodes) != 3 || graph.Nodes[2].ID != leaf.ID || graph.Nodes[2].Depth != 2 ||
			len(graph.Edges) != 2 || graph.Edges[0].LinkID != link.Definition.ID || graph.Edges[1].LinkID != extra.Definition.ID {
			t.Fatal("missing visible path across the two published hierarchies")
		}
	})
	var mysqlSource c.DataSource
	if mappedSource != nil {
		mysqlSource = verifyMappedLinkLifecycle(t, de, admin, outsider, dataServer.URL, definitionURL, publish, tenant, *mappedSource)
	} else {
		t.Log("mapped Link fixture requires a loopback MySQL Data DSN")
	}
	definitionInput := func(d c.Definition) c.Definition {
		encoded, err := json.Marshal(d)
		if err != nil {
			t.Fatal("copy definition input")
		}
		var copy c.Definition
		if json.Unmarshal(encoded, &copy) != nil {
			t.Fatal("decode definition input")
		}
		for _, property := range c.DefinitionProperties(&copy) {
			property.EnumValues, property.EnumETag = nil, ""
		}
		return copy
	}
	update := func(d c.CurrentDefinition, candidate c.Definition, publishStatus int) c.CurrentDefinition {
		var draft c.CurrentDefinition
		headers := admin.request("PUT", definitionURL(d.Definition.ID)+"/draft", definitionInput(candidate), map[string]string{"If-Match": `"` + d.ETag + `"`}, 200, &draft)
		admin.request("POST", definitionURL(d.Definition.ID)+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, publishStatus, nil)
		if publishStatus == 200 {
			admin.request("GET", definitionURL(d.Definition.ID), nil, nil, 200, &draft)
		}
		return draft
	}
	if execStore != nil {
		func() {
			release := sync.OnceFunc(func() { close(runner.release) })
			defer release()
			var session c.Session
			admin.request("GET", metaServer.URL+"/metadata/auth/session", nil, nil, 200, &session)
			policyURL := metaServer.URL + "/metadata/admin/policy"
			var policy c.PolicyRecord
			admin.request("GET", policyURL, nil, nil, 200, &policy)
			for _, operation := range []string{"function.invoke", "action.invoke"} {
				policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: session.User.RoleIDs[0], Effect: "allow", Operation: operation, ResourceID: "*"})
			}
			headers := admin.request("PUT", policyURL, policy.Current, map[string]string{"If-Match": `"` + policy.ETag + `"`}, 200, nil)
			admin.request("POST", policyURL+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
			admin = login(tenant, "admin")
			t.Run("DraftExecutionDeletion", func(t *testing.T) {
				client := *admin
				client.t = t
				verifyDraftExecutionDeletion(t, ctx, &client, execStore, runner, draftImpact, execConfig, tenant, session.User.ID, category.ID, group.ID, metaServer.URL, executionURL)
			})
			for _, mode := range []string{"running", "late-sync", "late-async"} {
				late, async := mode != "running", mode == "late-async"
				name, key, reached := "Running deletion function", c.NewID(), runner.started
				if async {
					name, reached = "Late asynchronous deletion function", execMetadata.read
				} else if late {
					name, key, reached = "Late deletion function", lateLifecycleClaimKey, claimStore.beforeClaim
				}
				item := publish(c.Definition{Kind: c.KindFunction, Name: name, Function: &c.Callable{
					SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 30, Source: "def main(inputs):\n    return {}\n"},
				}})
				path := definitionURL(item.Definition.ID)
				if async {
					execMetadata.target.Store(&item.Definition.ID)
				}
				match := map[string]string{"If-Match": `"` + item.ETag + `"`}
				callContext, cancelCall := context.WithCancel(ctx)
				defer cancelCall()
				body, err := json.Marshal(c.InvocationRequest{DefinitionID: item.Definition.ID, Async: async, Input: map[string]json.RawMessage{}})
				if err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequestWithContext(callContext, "POST", executionURL+"/execution/invocations", bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Host = "security.test:30011"
				req.Header.Set("Origin", publicSecurityOrigin)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-CSRF-Token", admin.csrf)
				req.Header.Set("Idempotency-Key", key)
				for _, cookie := range admin.cookies {
					req.AddCookie(cookie)
				}
				done := make(chan int, 1)
				go func() {
					response, err := client.Do(req)
					if err != nil {
						done <- 0
						return
					}
					response.Body.Close()
					done <- response.StatusCode
				}()
				select {
				case <-reached:
				case status := <-done:
					t.Fatalf("public invocation ended before runner entry: HTTP %d", status)
				case <-time.After(10 * time.Second):
					t.Fatal("public invocation did not reach runner")
				}
				admin.request("POST", path+"/disable", nil, match, 200, nil)
				if late {
					admin.request("DELETE", path, nil, match, 204, nil)
					if async {
						close(execMetadata.resume)
					} else {
						close(claimStore.releaseClaim)
					}
				} else {
					var blocker c.Error
					admin.request("DELETE", path, nil, match, 409, &blocker)
					if blocker.Code != "definition_execution_in_use" {
						t.Fatal("running invocation did not block deletion")
					}
					release()
				}
				select {
				case status := <-done:
					if async && status != 202 || !async && status != 403 && status != 404 && status != 409 {
						t.Fatalf("disabled definition did not block result delivery: HTTP %d", status)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("running invocation did not finish")
				}
				if late {
					record, err := execStore.FindKey(ctx, tenant, session.User.ID, key)
					if async {
						deadline := time.Now().Add(8 * time.Second)
						for err == nil && record.Invocation.Status != "failed" && time.Now().Before(deadline) {
							time.Sleep(25 * time.Millisecond)
							record, err = execStore.FindKey(ctx, tenant, session.User.ID, key)
						}
					}
					select {
					case <-runner.started:
						t.Fatal("late claim launched the deleted definition")
					default:
					}
					code := "authorization_changed"
					if async {
						code = "authorization_or_definition_changed"
					}
					if err != nil || record.Invocation.Status != "failed" || record.Invocation.Error == nil || record.Invocation.Error.Code != code {
						t.Fatal("late claim did not persist terminal authorization failure")
					}
				} else {
					admin.request("DELETE", path, nil, match, 204, nil)
				}
			}
		}()
		t.Run("ExternalInvocationBinding", func(t *testing.T) {
			client := *admin
			client.t = t
			verifyExternalInvocationBinding(t, &client, metaServer.URL, executionURL, runner.started, publish)
		})
		t.Run("InterruptedCurrentDeletion", func(t *testing.T) {
			client := *admin
			client.t = t
			fn := publish(c.Definition{Kind: c.KindFunction, Name: "停用后恢复中断调用", Function: &c.Callable{
				SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    return {}\n"},
			}})
			path := definitionURL(fn.Definition.ID)
			match := map[string]string{"If-Match": `"` + fn.ETag + `"`}
			invoke := executionURL + "/execution/invocations"
			req := c.InvocationRequest{DefinitionID: fn.Definition.ID, Input: map[string]json.RawMessage{}}
			key := map[string]string{"Idempotency-Key": lostCurrentFinishKey}
			client.request("POST", invoke, req, key, 500, nil)
			select {
			case <-runner.started:
			default:
				t.Fatal("original current invocation never reached the runner")
			}
			var session c.Session
			client.request("GET", metaServer.URL+"/metadata/auth/session", nil, nil, 200, &session)
			orphan, err := execStore.FindKey(ctx, tenant, session.User.ID, lostCurrentFinishKey)
			if err != nil || orphan.Invocation.Status != "running" {
				t.Fatal("current invocation did not retain its claim")
			}
			client.request("POST", path+"/disable", nil, match, 200, nil)
			client.request("GET", invoke+"/"+orphan.Invocation.ID, nil, nil, 404, nil)
			var blocked c.Error
			client.request("DELETE", path, nil, match, 409, &blocked)
			if blocked.Code != "definition_execution_in_use" {
				t.Fatalf("unexpected deletion blocker: %s", blocked.Code)
			}
			recoverExpiredInvocation(t, ctx, execStore, execConfig, orphan)
			client.request("GET", path+"/delete-preview", nil, match, 204, nil)
			client.request("POST", invoke, req, key, 404, nil)
			client.request("POST", path+"/restore", nil, match, 200, nil)
			var replay c.Invocation
			client.request("POST", invoke, req, key, 200, &replay)
			if replay.ID != orphan.Invocation.ID || replay.Status != "interrupted" || replay.Output != nil {
				t.Fatal("same-key replay did not return the original interrupted invocation")
			}
			select {
			case <-runner.started:
				t.Fatal("recovery or replay reran the interrupted invocation")
			default:
			}
			client.request("POST", path+"/disable", nil, match, 200, nil)
			client.request("DELETE", path, nil, match, 204, nil)
		})
		t.Run("ExternalWriteDeclarations", func(t *testing.T) {
			client := *admin
			client.t = t
			verifyExternalWriteDeclarations(t, &client, metaServer.URL, executionURL, runner.started, publish)
		})
		t.Run("LegacyWriteDeclarations", func(t *testing.T) {
			client := *admin
			client.t = t
			verifyLegacyWriteDeclarations(t, &client, me.DB(), tenant, category.ID, group.ID, metaServer.URL, executionURL)
		})
		target := publish(c.Definition{Kind: c.KindSchema, Name: "Write deletion target", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{Name: "Title", DataType: "string"}},
		}})
		for _, callable := range []*c.Callable{
			{SideEffects: "none"},
			{
				SideEffects: "dataWrite",
				DataWrite:   []c.DataWriteCapability{{SchemaID: target.Definition.ID, Operations: []string{"create"}}},
				Runtime:     &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 10, Source: "def main(inputs,ctx):\n    return {}\n"},
			},
		} {
			function := publish(c.Definition{Kind: c.KindFunction, Name: "Deletion function " + callable.SideEffects, Function: callable})
			path := definitionURL(function.Definition.ID)
			match := map[string]string{"If-Match": `"` + function.ETag + `"`}
			admin.request("POST", path+"/disable", nil, match, 200, nil)
			admin.request("GET", path+"/delete-preview", nil, match, 204, nil)
			// Model a durable claim arriving after preview from a caller that
			// captured the old definition before the lifecycle change.
			actionID := c.NewID()
			record := execution.Record{
				TenantID: tenant, SubjectID: "fixture", RequestKey: c.NewID(), RequestHash: strings.Repeat("a", 64),
				Root:           c.Definition{ID: actionID, Kind: c.KindAction, Action: &c.Callable{FunctionID: function.Definition.ID}},
				Implementation: function.Definition, DeadlineAt: time.Now().UTC().Add(time.Minute),
				Invocation: c.Invocation{ID: c.NewID(), DefinitionID: actionID, Kind: c.KindAction, Status: "running"},
			}
			if claimed, err := execStore.Claim(ctx, record); err != nil || !claimed {
				t.Fatal("create isolated in-flight invocation")
			}
			var blocker c.Error
			admin.request("DELETE", path, nil, match, 409, &blocker)
			if blocker.Code != "definition_execution_in_use" {
				t.Fatalf("unexpected in-flight deletion blocker: %s", blocker.Code)
			}
			if _, err := execStore.DB.ExecContext(ctx, `UPDATE af_execution_invocations
				SET record_json=JSON_REMOVE(record_json,'$.function.id') WHERE tenant_id=? AND id=?`, tenant, record.Invocation.ID); err != nil {
				t.Fatal(err)
			}
			for _, op := range []struct{ method, suffix string }{{"GET", "/delete-preview"}, {"DELETE", ""}} {
				admin.request(op.method, path+op.suffix, nil, match, 503, &blocker)
				if blocker.Code != "execution_impact_unavailable" {
					t.Fatalf("unexpected incomplete invocation response: %s", blocker.Code)
				}
			}
			admin.request("POST", path+"/restore", nil, match, 200, nil)
			if callable.SideEffects == "none" {
				admin.request("POST", path+"/disable", nil, match, 200, nil)
			} else {
				admin.request("POST", path+"/disable", nil, match, 503, &blocker)
			}
			record.Invocation.Status = "failed"
			if finished, err := execStore.Finish(ctx, record); err != nil || !finished {
				t.Fatal("finalize isolated in-flight invocation")
			}
			if callable.SideEffects != "none" {
				admin.request("POST", path+"/disable", nil, match, 200, nil)
			}
			admin.request("DELETE", path, nil, match, 204, nil)
			admin.request("POST", path+"/restore", nil, match, 404, nil)
		}
	}
	if execStore != nil {
		t.Run("ControlledDeletion", func(t *testing.T) {
			browser := *admin
			browser.t = t
			verifyControlledDeletion(t, ctx, &browser, outsider, me.DB(), metaServer.URL, tenant, password, login, publish)
		})
		t.Run("StageComputationBlocksSchemaDisable", func(t *testing.T) {
			browser := *admin
			browser.t = t
			fn := publish(c.Definition{Kind: c.KindFunction, Name: "Queued stage calculation", Function: &c.Callable{
				SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    return {}\n"},
			}})
			from, to, move, field := c.NewID(), c.NewID(), c.NewID(), c.NewID()
			model := publish(c.Definition{Kind: c.KindSchema, Name: "Stage calculation owner", Schema: &c.Schema{
				Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "Label", DataType: "string"}},
				Lifecycle: &c.SchemaLifecycle{InitialStageID: from, Stages: []c.LifecycleStage{
					{ID: from, Name: "Draft"}, {ID: to, Name: "Submitted", ComputeFunctionID: fn.Definition.ID},
				}, Transitions: []c.LifecycleTransition{{ID: move, Name: "Submit", From: from, To: to}}},
			}})
			path := definitionURL(model.Definition.ID)
			match := map[string]string{"If-Match": `"` + model.ETag + `"`}
			browser.request("GET", path+"/disable-preview", nil, match, 200, nil)
			instances := dataServer.URL + "/data/schemas/" + model.Definition.ID + "/instances"
			var row c.Instance
			browser.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("test")}}, nil, 201, &row)
			rowPath := instances + "/" + row.ID
			browser.request("POST", rowPath+"/lifecycle/transitions", map[string]string{"transitionId": move}, nil, 204, nil)
			var flow c.RecordLifecycle
			browser.request("GET", rowPath+"/lifecycle", nil, nil, 200, &flow)
			if len(flow.History) != 1 {
				t.Fatal("stage transition did not create a single run")
			}
			browser.request("GET", rowPath, nil, nil, 200, &row)
			browser.request("DELETE", rowPath, nil, map[string]string{"If-Match": `"` + row.ETag + `"`}, 204, nil)
			for _, check := range []struct{ method, route string }{{"GET", "/disable-preview"}, {"POST", "/disable"}} {
				var blocked c.Error
				browser.request(check.method, path+check.route, nil, match, 409, &blocked)
				if blocked.Code != "definition_stage_compute_in_use" {
					t.Fatalf("pending stage computation did not block lifecycle request: %s", blocked.Code)
				}
			}
			// Start delivery only after the record and its local history are gone.
			worker := dataConfig
			worker.WorkerContext, worker.ExecutionURL, worker.HTTPClient = t.Context(), executionURL, client
			data.NewHandler(worker)
			deadline := time.Now().Add(15 * time.Second)
			for {
				var state string
				if err := de.DB().QueryRowContext(ctx, "SELECT status FROM af_data_lifecycle_computations WHERE id=?", flow.History[0].ID).Scan(&state); err != nil {
					t.Fatal(err)
				}
				if state == "succeeded" {
					break
				}
				if time.Now().After(deadline) || state != "pending" && state != "queued" && state != "running" {
					t.Fatalf("stage calculation did not finish successfully: %s", state)
				}
				time.Sleep(100 * time.Millisecond)
			}
			browser.request("POST", path+"/disable", nil, match, 200, nil)
			browser.request("GET", path+"/delete-preview", nil, match, 204, nil)
			browser.request("DELETE", path, nil, match, 204, nil)
		})
	}
	// Check deletion both with a managed edge table and for a definition-only Link.
	for _, binding := range []*c.LinkStorageBinding{{Mode: "managed"}, nil} {
		prefix := "Managed"
		if binding == nil {
			prefix = "Unbound"
		}
		model := publish(c.Definition{Kind: c.KindSchema, Name: prefix + "DeletionSource", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: c.NewID(), Name: "Label", DataType: "string"}},
		}})
		target := publish(c.Definition{Kind: c.KindSchema, Name: prefix + "DeletionTarget", Schema: model.Definition.Schema})
		var occupied c.Error
		admin.request("DELETE", groupsPath+"/"+group.ID+"?previousName="+url.QueryEscape(group.Name), nil, nil, 409, &occupied)
		if occupied.Code != "organization_not_empty" {
			t.Fatalf("expected retained definition to block group removal, got %s", occupied.Code)
		}
		link := publish(c.Definition{Kind: c.KindLink, Name: prefix + "DeletionLink", Link: &c.Link{
			SourceSchemaID: model.Definition.ID, TargetSchemaID: target.Definition.ID,
			ForwardName: "Next", ReverseName: "Previous", Cardinality: "1:N", OnDelete: "restrict",
			StorageBinding: binding,
		}})
		modelPath := definitionURL(model.Definition.ID)
		modelMatch := map[string]string{"If-Match": `"` + model.ETag + `"`}
		var blocker c.Error
		admin.request("POST", modelPath+"/disable", nil, modelMatch, 409, &blocker)
		if blocker.Code != "definition_in_use" {
			t.Fatalf("want Link dependency to block Schema disable, got %s", blocker.Code)
		}
		var reviewer c.Role
		admin.request("POST", metaServer.URL+"/metadata/admin/roles", c.RoleInput{Name: prefix + " reviewer"}, nil, 201, &reviewer)
		if binding == nil {
			var caps struct{ DefinitionOnlyLinkLifecycle, DisabledDefinitionOnlyLinkDelete bool }
			admin.request("GET", metaServer.URL+"/metadata/capabilities", nil, nil, 200, &caps)
			if !caps.DefinitionOnlyLinkLifecycle || !caps.DisabledDefinitionOnlyLinkDelete {
				t.Fatal("definition-only Link lifecycle capabilities missing")
			}
			path := definitionURL(link.Definition.ID)
			match := map[string]string{"If-Match": `"` + link.ETag + `"`}
			outsider.request("GET", path+"/disable-preview", nil, match, 404, nil)
			admin.request("GET", path+"/disable-preview", nil, match, 200, nil)
			policyPath := metaServer.URL + "/metadata/admin/policy"
			var original c.PolicyRecord
			admin.request("GET", policyPath, nil, nil, 200, &original)
			draft := original.Current
			draft.Rules = append(append([]c.PermissionRule(nil), draft.Rules...), c.PermissionRule{
				ID: c.NewID(), RoleID: reviewer.ID, Effect: "allow", Operation: "link.query", ResourceID: link.Definition.ID,
			})
			headers := admin.request("PUT", policyPath, draft, map[string]string{"If-Match": `"` + original.ETag + `"`}, 200, nil)
			for _, op := range []struct{ method, suffix string }{{"GET", "/disable-preview"}, {"POST", "/disable"}} {
				var blocked c.Error
				admin.request(op.method, path+op.suffix, nil, match, 409, &blocked)
				if blocked.Code != "definition_policy_in_use" {
					t.Fatalf("definition-only Link ignored policy change: %s", blocked.Code)
				}
			}
			admin.request("PUT", policyPath, original.Current, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
			admin.request("POST", path+"/disable", nil, match, 200, nil)
			admin.request("GET", path+"/restore-preview", nil, match, 200, nil)
			var restored c.CurrentDefinition
			admin.request("POST", path+"/restore", nil, match, 200, &restored)
			if restored.Status != "active" || restored.Definition.ID != link.Definition.ID || restored.Definition.Link.StorageBinding != nil {
				t.Fatal("restoring a definition-only Link changed its identity or binding")
			}
		}
		for _, current := range []c.CurrentDefinition{link, model, target} {
			path := definitionURL(current.Definition.ID)
			match := map[string]string{"If-Match": `"` + current.ETag + `"`}
			admin.request("DELETE", path, nil, match, 409, nil)
			admin.request("POST", path+"/disable", nil, match, 200, nil)
			admin.request("GET", path+"/delete-preview", nil, match, 204, nil)
			outsider.request("DELETE", path, nil, match, 404, nil)
			admin.request("DELETE", path, nil, map[string]string{"If-Match": `"stale"`}, 412, nil)
			if current.Definition.Kind == c.KindLink {
				for _, endpoint := range []c.CurrentDefinition{model, target} {
					endpointPath := definitionURL(endpoint.Definition.ID)
					var report c.DefinitionDependencyImpact
					admin.request("GET", endpointPath+"/dependencies", nil, nil, 200, &report)
					found := false
					for _, ref := range report.Dependents {
						if ref.Definition.ID == current.Definition.ID && ref.Definition.View == "current" && ref.Definition.Status == "disabled" {
							found = true
						}
					}
					if !found {
						t.Fatal("dependency report lost the disabled Link blocking its endpoint")
					}
					endpointMatch := map[string]string{"If-Match": `"` + endpoint.ETag + `"`}
					for _, attempt := range []struct{ method, suffix string }{{"GET", "/disable-preview"}, {"POST", "/disable"}} {
						var blocked c.Error
						admin.request(attempt.method, endpointPath+attempt.suffix, nil, endpointMatch, 409, &blocked)
						if blocked.Code != "definition_in_use" {
							t.Fatalf("disabled Link did not block endpoint lifecycle operation: %s", blocked.Code)
						}
					}
				}
				policyPath := metaServer.URL + "/metadata/admin/policy"
				var original c.PolicyRecord
				admin.request("GET", policyPath, nil, nil, 200, &original)
				draft := original.Current
				draft.Rules = append(append([]c.PermissionRule(nil), draft.Rules...), c.PermissionRule{
					ID: c.NewID(), RoleID: reviewer.ID, Effect: "allow", Operation: "definition.read", ResourceID: current.Definition.ID,
				})
				headers := admin.request("PUT", policyPath, draft, map[string]string{"If-Match": `"` + original.ETag + `"`}, 200, nil)
				var blocked c.Error
				admin.request("DELETE", path, nil, match, 409, &blocked)
				if blocked.Code != "definition_policy_in_use" {
					t.Fatalf("policy saved after preview did not block deletion: %s", blocked.Code)
				}
				var retained c.CurrentDefinition
				admin.request("GET", path, nil, nil, 200, &retained)
				if retained.Status != "disabled" || retained.ETag != current.ETag {
					t.Fatal("rejected deletion changed the retained Link")
				}
				var discarded c.PolicyRecord
				draftMatch := map[string]string{"If-Match": headers.Get("ETag")}
				outsider.request("DELETE", policyPath+"/draft", nil, draftMatch, 412, nil)
				admin.request("DELETE", policyPath+"/draft", nil, draftMatch, 200, &discarded)
				if discarded.Draft != nil || discarded.State != original.State || discarded.ETag == original.ETag {
					t.Fatal("discarding the blocking policy draft changed effective authorization or reused its token")
				}
				verifyLinkDeletionRollback(t, ctx, admin, me.DB(), definitionURL, current, model, target)
			} else {
				admin.request("DELETE", path, nil, match, 204, nil)
				admin.request("DELETE", path, nil, match, 204, nil)
			}
			admin.request("GET", path, nil, nil, 404, nil)
		}
	}
	{
		var destination, destinationGroup c.Organization
		admin.request("POST", categoriesPath, map[string]string{"name": "Move destination"}, nil, 201, &destination)
		admin.request("POST", groupsPath, map[string]string{"name": "Move destination group", "categoryId": destination.ID}, nil, 201, &destinationGroup)
		field := c.NewID()
		model := publish(c.Definition{Kind: c.KindSchema, Name: "Movable model", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "Label", DataType: "string"}},
		}})
		link := publish(c.Definition{Kind: c.KindLink, Name: "Movable link", Link: &c.Link{
			SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID,
			ForwardName: "Next", ReverseName: "Previous", Cardinality: "1:N", OnDelete: "restrict",
			StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
		}})
		function := publish(c.Definition{Kind: c.KindFunction, Name: "Movable function", Function: &c.Callable{
			SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    return {}\n"},
		}})
		action := publish(c.Definition{Kind: c.KindAction, Name: "Movable action", Action: &c.Callable{SideEffects: "none", FunctionID: function.Definition.ID}})
		enum := publish(c.Definition{Kind: c.KindEnum, Name: "Movable enum", Enum: &c.Enum{Values: []c.EnumValue{{Code: "ready", Label: "Ready"}}}})
		path := definitionURL(model.Definition.ID)
		instances := dataServer.URL + "/data/schemas/" + model.Definition.ID + "/instances"
		var instance c.Instance
		admin.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw("retained")}}, nil, 201, &instance)
		candidate := definitionInput(model.Definition)
		candidate.CategoryID = destination.ID
		match := map[string]string{"If-Match": `"` + model.ETag + `"`}
		admin.request("PUT", path+"/draft", candidate, match, 400, nil)
		candidate.GroupID = destinationGroup.ID
		var foreignCategory, foreignGroup c.Organization
		outsider.request("POST", categoriesPath, map[string]string{"name": "Foreign move destination"}, nil, 201, &foreignCategory)
		outsider.request("POST", groupsPath, map[string]string{"name": "Foreign group", "categoryId": foreignCategory.ID}, nil, 201, &foreignGroup)
		foreignCandidate := candidate
		foreignCandidate.CategoryID, foreignCandidate.GroupID = foreignCategory.ID, foreignGroup.ID
		admin.request("PUT", path+"/draft", foreignCandidate, match, 404, nil)

		var moverRole c.Role
		admin.request("POST", metaServer.URL+"/metadata/admin/roles", c.RoleInput{Name: "Model editor"}, nil, 201, &moverRole)
		admin.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{
			Username: "model-editor", DisplayName: "Model editor", Password: password, Enabled: true, RoleIDs: []string{moverRole.ID},
		}, nil, 201, nil)
		policyPath := metaServer.URL + "/metadata/admin/policy"
		var moverPolicy c.PolicyRecord
		admin.request("GET", policyPath, nil, nil, 200, &moverPolicy)
		for _, operation := range []string{"definition.edit", "definition.publish"} {
			moverPolicy.Current.Rules = append(moverPolicy.Current.Rules, c.PermissionRule{
				ID: c.NewID(), RoleID: moverRole.ID, Effect: "allow", Operation: operation, ResourceID: model.Definition.ID,
			})
		}
		moverPolicy.Current.Rules = append(moverPolicy.Current.Rules, c.PermissionRule{
			ID: c.NewID(), RoleID: moverRole.ID, Effect: "allow", Operation: "definition.edit", ResourceID: link.Definition.ID,
		})
		headers := admin.request("PUT", policyPath, moverPolicy.Current, map[string]string{"If-Match": `"` + moverPolicy.ETag + `"`}, 200, nil)
		admin.request("POST", policyPath+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin = login(tenant, "admin")
		editor := login(tenant, "model-editor")
		for _, item := range []c.CurrentDefinition{model, link, enum, action, function} {
			itemPath := definitionURL(item.Definition.ID)
			modified := definitionInput(item.Definition)
			modified.Name += " draft"
			var pending, retained c.CurrentDefinition
			saved := admin.request("PUT", itemPath+"/draft", modified, map[string]string{"If-Match": `"` + item.ETag + `"`}, 200, &pending)
			pendingMatch := map[string]string{"If-Match": saved.Get("ETag")}
			admin.request("DELETE", itemPath+"/draft", nil, nil, 428, nil)
			admin.request("DELETE", itemPath+"/draft", nil, map[string]string{"If-Match": `"` + item.ETag + `"`}, 412, nil)
			outsider.request("DELETE", itemPath+"/draft", nil, pendingMatch, 404, nil)
			if item.Definition.Kind == c.KindEnum {
				editor.request("DELETE", itemPath+"/draft", nil, pendingMatch, 403, nil)
			}
			author := admin
			if item.Definition.Kind == c.KindLink {
				author = editor // This role has edit alone on the Link.
				author.request("GET", itemPath, nil, nil, 404, nil)
			}
			author.request("DELETE", itemPath+"/draft", nil, pendingMatch, 204, nil)
			author.request("DELETE", itemPath+"/draft", nil, pendingMatch, 404, nil)
			admin.request("GET", itemPath+"/draft", nil, nil, 404, nil)
			admin.request("GET", itemPath, nil, nil, 200, &retained)
			if retained.Status != "active" || retained.ETag != item.ETag || retained.Definition.ID != item.Definition.ID || retained.Definition.Name != item.Definition.Name {
				t.Fatalf("discard changed the current %s", item.Definition.Kind)
			}
			var count int
			if err := me.DB().QueryRow("SELECT COUNT(*) FROM af_meta_outbox WHERE tenant_id=? AND object_id=? AND event_type='definition.draft_discarded' AND payload->>'$.digest'=?", tenant, item.Definition.ID, pending.ETag).Scan(&count); err != nil || count != 1 {
				t.Fatalf("discard %s: got %d matching audit events, error %v", item.Definition.Kind, count, err)
			}
		}
		editor.request("PUT", path+"/draft", candidate, match, 403, nil)
		collision := candidate
		collision.ID = ""
		var other c.CurrentDefinition
		admin.request("POST", metaServer.URL+"/metadata/definitions", collision, nil, 201, &other)
		var draft, current c.CurrentDefinition
		admin.request("PUT", path+"/draft", candidate, match, 200, &draft)
		admin.request("GET", path, nil, nil, 200, &current)
		if current.Definition.CategoryID != category.ID {
			t.Fatal("saving the draft changed the current category")
		}
		var occupied c.Error
		admin.request("DELETE", groupsPath+"/"+destinationGroup.ID+"?previousName="+url.QueryEscape(destinationGroup.Name), nil, nil, 409, &occupied)
		if occupied.Code != "organization_not_empty" {
			t.Fatal("destination group was not reserved by the saved draft")
		}
		draftMatch := map[string]string{"If-Match": `"` + draft.ETag + `"`}
		editor.request("POST", path+"/publish", nil, draftMatch, 403, nil)
		var conflict c.Error
		admin.request("POST", path+"/publish", nil, draftMatch, 409, &conflict)
		if conflict.Code != "name_conflict" {
			t.Fatalf("unexpected target name conflict: %s", conflict.Code)
		}
		candidate.Name = "Moved model"
		// Both writers start from the same saved draft. The tenant transaction
		// must admit exactly one replacement.
		statuses := make(chan int, 2)
		start := make(chan struct{})
		for _, name := range []string{candidate.Name, "Moved model alternate"} {
			replacement := candidate
			replacement.Name = name
			raw, err := json.Marshal(replacement)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequestWithContext(ctx, "PUT", path+"/draft", bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "security.test:30011"
			req.Header.Set("Origin", publicSecurityOrigin)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", admin.csrf)
			req.Header.Set("If-Match", draftMatch["If-Match"])
			for _, cookie := range admin.cookies {
				req.AddCookie(cookie)
			}
			go func() {
				<-start
				response, err := client.Do(req)
				if err != nil {
					statuses <- 0
					return
				}
				response.Body.Close()
				statuses <- response.StatusCode
			}()
		}
		close(start)
		first, second := <-statuses, <-statuses
		if !(first == 200 && second == 412 || first == 412 && second == 200) {
			t.Fatalf("concurrent draft edits returned %d and %d, want one success and one precondition failure", first, second)
		}
		admin.request("GET", path+"/draft", nil, nil, 200, &draft)
		admin.request("POST", path+"/publish", nil, draftMatch, 412, nil)
		admin.request("DELETE", path+"/draft", nil, draftMatch, 412, nil)
		admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": `"` + draft.ETag + `"`}, 200, nil)
		admin.request("GET", path, nil, nil, 200, &current)
		if current.Definition.ID != model.Definition.ID || current.Definition.CategoryID != destination.ID || current.Definition.GroupID != destinationGroup.ID {
			t.Fatal("published move changed identity or failed to update directory")
		}
		admin.request("GET", instances+"/"+instance.ID, nil, nil, 200, &instance)
		if string(instance.Values[field]) != `"retained"` {
			t.Fatal("published move lost existing data")
		}
		for _, item := range []c.CurrentDefinition{link, function, action, enum} {
			path := definitionURL(item.Definition.ID)
			candidate := definitionInput(item.Definition)
			candidate.CategoryID, candidate.GroupID = destination.ID, destinationGroup.ID
			var draft, moved c.CurrentDefinition
			match := map[string]string{"If-Match": `"` + item.ETag + `"`}
			admin.request("PUT", path+"/draft", candidate, match, 200, &draft)
			admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": `"` + draft.ETag + `"`}, 200, nil)
			admin.request("GET", path, nil, nil, 200, &moved)
			if moved.Definition.ID != item.Definition.ID || moved.Definition.CategoryID != destination.ID || moved.Definition.GroupID != destinationGroup.ID {
				t.Fatalf("published %s move changed identity or failed to update directory", item.Definition.Kind)
			}
			switch item.Definition.Kind {
			case c.KindLink:
				if moved.Definition.Link.SourceSchemaID != model.Definition.ID || moved.Definition.Link.TargetSchemaID != model.Definition.ID {
					t.Fatal("moved Link lost its endpoint bindings")
				}
			case c.KindAction:
				if moved.Definition.Action.FunctionID != function.Definition.ID {
					t.Fatal("moved Action lost its Function binding")
				}
			}
		}
	}
	// Verify the published stage notification declaration survives the
	// Metadata/Data boundary without appearing in the record workflow response.
	var role c.Role
	admin.request("POST", metaServer.URL+"/metadata/admin/roles", c.RoleInput{Name: "Workflow recipient"}, nil, 201, &role)
	var recipient c.User
	admin.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{Username: "workflow", Password: password, DisplayName: "Workflow recipient", Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &recipient)
	var peer, ungrouped c.User
	admin.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{Username: "workflow-peer", Password: password, DisplayName: "Workflow peer", Enabled: true}, nil, 201, &peer)
	admin.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{Username: "workflow-ungrouped", Password: password, DisplayName: "Workflow ungrouped", Enabled: true}, nil, 201, &ungrouped)
	admin.request("POST", metaServer.URL+"/metadata/admin/user-groups", c.UserGroupInput{Name: "Workflow team", Enabled: true, UserIDs: []string{recipient.ID, peer.ID}}, nil, 201, nil)
	account := recipient.ID
	from, to, move, field := c.NewID(), c.NewID(), c.NewID(), c.NewID()
	workflow := publish(c.Definition{Kind: c.KindSchema, Name: "WorkflowVerification", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: field, Name: "Title", DataType: "string"}},
		Lifecycle: &c.SchemaLifecycle{InitialStageID: from,
			Stages:      []c.LifecycleStage{{ID: from, Name: "Draft"}, {ID: to, Name: "Review", NotifyAccountIDs: []string{account}}},
			Transitions: []c.LifecycleTransition{{ID: move, Name: "Submit", From: from, To: to}}},
	}})
	if stages := workflow.Definition.Schema.Lifecycle.Stages; len(stages[1].NotifyAccountIDs) != 1 || stages[1].NotifyAccountIDs[0] != account {
		t.Fatal("published stage notification configuration was lost")
	}
	policyURL := metaServer.URL + "/metadata/admin/policy"
	var policy c.PolicyRecord
	admin.request("GET", policyURL, nil, nil, 200, &policy)
	for _, operation := range []string{"instance.read", "instance.query"} {
		policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: operation, ResourceID: workflow.Definition.ID, ReadFields: []string{"*"}})
	}
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.patch", ResourceID: workflow.Definition.ID, WriteFields: []string{field}})
	policyHeaders := admin.request("PUT", policyURL, policy.Current, map[string]string{"If-Match": `"` + policy.ETag + `"`}, 200, nil)
	admin.request("POST", policyURL+"/publish", nil, map[string]string{"If-Match": policyHeaders.Get("ETag")}, 200, nil)
	admin = login(tenant, "admin")
	reader := login(tenant, "workflow")
	t.Run("SharedMentionDirectory", func(t *testing.T) {
		reader := *reader
		reader.t = t
		var directory struct{ Data []struct{ ID, Label string } }
		reader.request("GET", metaServer.URL+"/metadata/auth/mention-accounts?prefix=Workflow", nil, nil, 200, &directory)
		found := map[string]string{}
		for _, item := range directory.Data {
			found[item.ID] = item.Label
		}
		if len(directory.Data) != 2 || found[recipient.ID] != recipient.DisplayName || found[peer.ID] != peer.DisplayName {
			t.Fatal("mention directory did not return exactly the enabled same-group accounts")
		}
	})
	workflowURL := dataServer.URL + "/data/schemas/" + workflow.Definition.ID + "/instances"
	var workflowRecord c.Instance
	const workflowTitle = "Workflow record for inbox verification"
	admin.request("POST", workflowURL, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{field: raw(workflowTitle)}}, nil, 201, &workflowRecord)
	lifecycleURL := workflowURL + "/" + workflowRecord.ID + "/lifecycle"
	admin.request("POST", lifecycleURL+"/transitions", map[string]string{"transitionId": move}, nil, 204, nil)
	var flow c.RecordLifecycle
	admin.request("GET", lifecycleURL, nil, nil, 200, &flow)
	if flow.StageID != to || len(flow.History) != 1 || flow.History[0].NotificationFailed || len(flow.Stages[1].NotifyAccountIDs) != 0 {
		t.Fatalf("unexpected workflow state: %+v", flow)
	}
	var notices c.RecordNoticePage
	reader.request("GET", dataServer.URL+"/data/inbox/notifications", nil, nil, 200, &notices)
	if len(notices.Data) != 1 || notices.Data[0].ID != flow.History[0].ID || notices.Data[0].Kind != "lifecycle_transition" || notices.Data[0].RecordID != workflowRecord.ID {
		t.Fatalf("configured account did not receive the committed run notice: %+v", notices)
	}
	verifyBrowser := func(t *testing.T, session *publicSecurityHTTP, comment string) {
		t.Helper()
		appDist := os.Getenv("ONTOLOGY_TEST_FLOW_APP_DIST")
		if os.Getenv("ONTOLOGY_TEST_FLOW_BROWSER") != "1" || (comment != "" && appDist == "") {
			return
		}
		browserCtx, cancelBrowser := context.WithTimeout(ctx, 45*time.Second)
		defer cancelBrowser()
		command := exec.CommandContext(browserCtx, "node", filepath.Join("..", "..", "apps", "web", "e2e", "flow-browser.mjs"))
		var input bytes.Buffer
		if err := json.NewEncoder(&input).Encode(map[string]string{
			"inbox":      dataServer.URL + "/data/inbox/notifications",
			"cookieName": session.cookies[0].Name, "cookieValue": session.cookies[0].Value,
			"run": flow.History[0].ID, "record": workflowRecord.ID,
			"metadata": metaServer.URL, "schema": workflow.Definition.ID, "field": field,
			"title": workflowTitle, "appDist": appDist, "comment": comment,
		}); err != nil {
			t.Fatal("encode isolated browser fixture")
		}
		command.Stdin = &input
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			switch strings.ToUpper(key) {
			case "SYSTEMROOT", "WINDIR", "PATH", "PATHEXT", "TEMP", "TMP", "LOCALAPPDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "USERPROFILE":
				command.Env = append(command.Env, entry)
			}
		}
		if output, err := command.Output(); err != nil {
			t.Fatalf("isolated browser inbox verification failed: %v (%s)", err, output)
		}
	}
	verifyBrowser(t, reader, "")
	noticeURL := dataServer.URL + "/data/inbox/notifications/lifecycle_transition/" + workflow.Definition.ID + "/" + workflowRecord.ID + "/" + flow.History[0].ID
	reader.request("PUT", noticeURL, nil, nil, 204, nil)
	reader.request("PUT", noticeURL, nil, nil, 204, nil)
	reader.request("GET", dataServer.URL+"/data/inbox/notifications", nil, nil, 200, &notices)
	if len(notices.Data) != 1 || !notices.Data[0].Read || notices.Unread == nil || notices.Unread.Count != 0 {
		t.Fatalf("marking the stage notice read did not update the inbox: %+v", notices)
	}
	t.Run("RecordCommentReplies", func(t *testing.T) {
		// Keep request failures associated with this subtest.
		admin, reader, outsider := *admin, *reader, *outsider
		admin.t, reader.t, outsider.t = t, t, t
		recordPath := workflowURL + "/" + workflowRecord.ID
		thread := recordPath + "/comments"
		input := map[string]string{"body": "Please review", "requestId": c.NewID()}
		var parent, replay, reply c.RecordComment
		reader.request("POST", thread, input, nil, 201, &parent)
		reader.request("POST", thread, input, nil, 200, &replay)
		if replay.ID != parent.ID || parent.Author != recipient.ID {
			t.Fatal("comment author or replay identity changed")
		}
		admin.request("POST", thread, map[string]string{"body": "Reviewed", "requestId": c.NewID(), "parentId": parent.ID}, nil, 201, &reply)
		reader.request("PATCH", thread+"/"+parent.ID, map[string]string{"body": "Review requested"}, map[string]string{"If-Match": "\"" + parent.ETag + "\""}, 204, nil)
		outsider.request("GET", thread, nil, nil, 404, nil)
		inboxPath := dataServer.URL + "/data/inbox/comment-replies"
		type inboxItem struct{ ID, RecordID string }
		var inbox struct{ Data []inboxItem }
		reader.request("GET", inboxPath, nil, nil, 200, &inbox)
		if len(inbox.Data) != 1 || inbox.Data[0].ID != reply.ID || inbox.Data[0].RecordID != workflowRecord.ID {
			t.Fatal("reply did not reach the original author")
		}
		mark := recordPath + "/comment-replies/" + reply.ID
		reader.request("PUT", mark, nil, nil, 204, nil)
		reader.request("PUT", mark, nil, nil, 204, nil)
		reader.request("GET", inboxPath, nil, nil, 200, &inbox)
		if len(inbox.Data) != 0 {
			t.Fatal("read reply remained in the unread inbox")
		}
		admin.request("POST", thread, map[string]string{"body": "Follow-up", "requestId": c.NewID(), "parentId": parent.ID}, nil, 201, &reply)
		reader.request("GET", inboxPath, nil, nil, 200, &inbox)
		if len(inbox.Data) != 1 || inbox.Data[0].ID != reply.ID {
			t.Fatal("follow-up did not reach the unread inbox before revocation")
		}
		verifyBrowser(t, &reader, "allowed")
		var current c.PolicyRecord
		admin.request("GET", policyURL, nil, nil, 200, &current)
		for i, rule := range current.Current.Rules {
			if rule.RoleID == role.ID && rule.Operation == "instance.read" && rule.ResourceID == workflow.Definition.ID {
				current.Current.Rules = append(current.Current.Rules[:i], current.Current.Rules[i+1:]...)
				break
			}
		}
		headers := admin.request("PUT", policyURL, current.Current, map[string]string{"If-Match": "\"" + current.ETag + "\""}, 200, nil)
		admin.request("POST", policyURL+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		revoked := login(tenant, "workflow")
		revoked.t = t
		revoked.request("GET", thread, nil, nil, 403, nil)
		revoked.request("GET", inboxPath, nil, nil, 200, &inbox)
		if len(inbox.Data) != 0 {
			t.Fatal("unread reply remained visible after record read access was revoked")
		}
		revoked.request("PUT", recordPath+"/comment-replies/"+reply.ID, nil, nil, 403, nil)
		verifyBrowser(t, revoked, "revoked")
	})
	admin = login(tenant, "admin")
	t.Run("PropertyFiles", func(t *testing.T) {
		client, other := *admin, *outsider
		client.t, other.t = t, t
		verifyPropertyFiles(t, &client, &other, dataServer.URL, policyURL, tenant, role.ID, login, publish)
		admin, reader = login(tenant, "admin"), login(tenant, "workflow")
	})
	t.Run("RecordCollaboration", func(t *testing.T) {
		title := c.NewID()
		model := publish(c.Definition{Kind: c.KindSchema, Name: "RecordCollaboration", Schema: &c.Schema{
			Mode: "schema_2_db", StorageLayout: "single",
			Properties: []c.Property{{ID: title, Name: "Title", DataType: "string", Required: true}},
		}})
		// RecordCommentReplies may have revoked access to the workflow model.
		// Extend the current policy only for this independent managed schema.
		schemaID := model.Definition.ID
		client := *admin
		client.t = t
		var current c.PolicyRecord
		client.request("GET", policyURL, nil, nil, 200, &current)
		current.Current.Rules = append(current.Current.Rules,
			c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.read", ResourceID: schemaID, ReadFields: []string{title}},
			c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.patch", ResourceID: schemaID, WriteFields: []string{title}},
		)
		headers := client.request("PUT", policyURL, current.Current, map[string]string{"If-Match": strconv.Quote(current.ETag)}, 200, nil)
		client.request("POST", policyURL+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		admin, reader = login(tenant, "admin"), login(tenant, "workflow")
		verifyRecordCollaboration(t, *admin, *reader, dataServer.URL, schemaID, title, recipient.ID)
	})
	states := publish(c.Definition{Kind: c.KindEnum, Name: "工单状态", Enum: &c.Enum{Values: []c.EnumValue{{Code: "ready", Label: "待办"}, {Code: "legacy", Label: "旧状态"}}}})
	code, state, note := c.NewID(), c.NewID(), c.NewID()
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "工单", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: code, Name: "代码", DataType: "string", Required: true}, {ID: state, Name: "状态", DataType: "string", Required: true, EnumID: states.Definition.ID}, {ID: note, Name: "备注", DataType: "string", Nullable: true}}}})
	verifyDefinitionImpactHTTP(t, admin, outsider, client, metaServer.URL, tenant, category, group, schema.Definition.ID, states.Definition.ID)
	baseURL := dataServer.URL + "/data/schemas/" + schema.Definition.ID + "/instances"
	create := func(label, value string, want int) c.Instance {
		var item c.Instance
		admin.request("POST", baseURL, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{code: raw(label), state: raw(value)}}, nil, want, &item)
		return item
	}
	legacy := create("old", "legacy", 201)
	create("new", "ready", 201)
	create("invalid", "unknown", 422)
	outsider.request("GET", baseURL+"/"+legacy.ID, nil, nil, 404, nil)
	var form c.FormDefinition
	admin.request("GET", dataServer.URL+"/data/schemas/"+schema.Definition.ID+"/form", nil, nil, 200, &form)
	if len(form.Definition.Schema.Properties) != 3 || len(form.Definition.Schema.Properties[1].EnumValues) != 2 || form.Definition.Schema.Properties[1].EnumValues[0].Label != "待办" {
		t.Fatal("minimal form omitted current authorized enum options")
	}
	forged := definitionInput(schema.Definition)
	forged.ID, forged.Name = "", "伪造枚举上下文"
	forged.Schema.Properties[1].EnumValues = []c.EnumValue{{Code: "attacker", Label: "客户端伪造"}}
	forged.Schema.Properties[1].EnumETag = "client-controlled"
	admin.request("POST", metaServer.URL+"/metadata/definitions", forged, nil, 400, nil)
	query := c.QuerySpec{From: c.Source{SchemaID: schema.Definition.ID}, Select: []string{code, state}, Page: c.Page{Limit: 1}}
	var page c.QueryResult
	admin.request("POST", dataServer.URL+"/data/query", query, nil, 200, &page)
	if !page.HasMore || page.NextCursor == "" {
		t.Fatal("enum pagination did not produce a continuation")
	}
	oldCursor := page.NextCursor
	// An enum edit changes dependent query semantics even when Schema IDs and
	// Schema content remain unchanged.
	nextStates := states.Definition
	nextStates.Enum = &c.Enum{Values: []c.EnumValue{{Code: "ready", Label: "待处理"}, {Code: "legacy", Label: "旧状态", Deprecated: true}, {Code: "done", Label: "已完成"}}}
	states = update(states, nextStates, 200)
	query.Page.Cursor = oldCursor
	admin.request("POST", dataServer.URL+"/data/query", query, nil, 422, nil)
	var kept c.Instance
	admin.request("GET", baseURL+"/"+legacy.ID, nil, nil, 200, &kept)
	if string(kept.Values[state]) != `"legacy"` {
		t.Fatal("deprecated enum code lost its stored identity")
	}
	admin.request("PATCH", baseURL+"/"+legacy.ID, c.WriteRequest{Values: map[string]json.RawMessage{note: raw("保留旧状态")}}, map[string]string{"If-Match": `"` + kept.ETag + `"`}, 200, &kept)
	create("deprecated", "legacy", 422)
	create("completed", "done", 201)
	// Field append and default backfill must preserve object identity and make
	// previously fetched concurrency tokens stale.
	priority := c.NewID()
	candidate := definitionInput(schema.Definition)
	copiedSchema := *candidate.Schema
	copiedSchema.Properties = append(append([]c.Property{}, copiedSchema.Properties...), c.Property{ID: priority, Name: "优先级", DataType: "int64", Required: true, Default: raw("9007199254740993")})
	copiedSchema.Indexes = []c.Index{{ID: c.NewID(), Name: "代码唯一", Unique: true, FieldIDs: []string{code}}}
	candidate.Schema = &copiedSchema
	var draft c.CurrentDefinition
	headers := admin.request("PUT", definitionURL(schema.Definition.ID)+"/draft", candidate, map[string]string{"If-Match": `"` + schema.ETag + `"`}, 200, &draft)
	var preview c.PrepareResult
	admin.request("POST", definitionURL(schema.Definition.ID)+"/preview", nil, nil, 200, &preview)
	if len(preview.Statements) == 0 {
		t.Fatal("structure preview omitted migration statements")
	}
	var before c.Instance
	admin.request("GET", baseURL+"/"+legacy.ID, nil, nil, 200, &before)
	if _, exists := before.Values[priority]; exists || before.ETag != kept.ETag {
		t.Fatal("read-only preview altered an existing object")
	}
	admin.request("POST", definitionURL(schema.Definition.ID)+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	admin.request("GET", baseURL+"/"+legacy.ID, nil, nil, 200, &kept)
	if kept.ID != legacy.ID || string(kept.Values[priority]) != `"9007199254740993"` || kept.ETag == before.ETag {
		t.Fatal("migration lost identity, precise default or concurrency invalidation")
	}
	admin.request("PATCH", baseURL+"/"+legacy.ID, c.WriteRequest{Values: map[string]json.RawMessage{note: raw("过期编辑")}}, map[string]string{"If-Match": `"` + before.ETag + `"`}, 412, nil)
	create("new", "ready", 409)
	verifySavedQueriesAndAggregatesHTTP(t, admin, outsider, client, metaServer.URL, dataServer.URL, tenant, category, group, schema.Definition.ID, code, state, priority)
	// Removed codes and destructive schema edits remain explicit rejections.
	removed := states.Definition
	removed.Enum = &c.Enum{Values: []c.EnumValue{{Code: "ready", Label: "待处理"}, {Code: "done", Label: "已完成"}}}
	update(states, removed, 422)
	admin.request("GET", definitionURL(schema.Definition.ID), nil, nil, 200, &schema)
	destructive := schema.Definition
	changedSchema := *destructive.Schema
	changedSchema.Properties = append([]c.Property{}, changedSchema.Properties...)
	changedSchema.Properties[0].DataType = "boolean"
	destructive.Schema = &changedSchema
	update(schema, destructive, 422)
	admin.request("GET", baseURL+"/"+legacy.ID, nil, nil, 200, nil)
	t.Run("CrossSourceLinkSessions", func(t *testing.T) {
		if crossLinkDSN == "" {
			t.Skip("set ONTOLOGY_TEST_CROSS_LINK_PG_DSN to an isolated PostgreSQL source")
		}
		if postgresSource == nil {
			t.Fatal("cross-source fixture needs a loopback MySQL Data source")
		}
		verifyCrossSourceLinkSessions(t, de, mysqlSource, *postgresSource, crossLinkDSN, tenant, password, metaServer.URL, dataServer.URL, login, publish, outsider)
	})
}

func verifyRecordCollaboration(t *testing.T, admin, reader publicSecurityHTTP, base, schemaID, title, recipientID string) {
	t.Helper()
	admin.t, reader.t = t, t
	match := func(etag string) map[string]string { return map[string]string{"If-Match": strconv.Quote(etag)} }
	instances := base + "/data/schemas/" + schemaID + "/instances"
	var row c.Instance
	admin.request("POST", instances, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw("Draft")}}, nil, 201, &row)
	path := instances + "/" + row.ID
	t.Cleanup(func() {
		admin.request("DELETE", path, nil, match(row.ETag), 204, nil)
	})

	// The same account also receives workflow notifications in the parent test.
	inbox := base + "/data/inbox/notifications"
	notice := func(kind string, read bool) string {
		t.Helper()
		var page c.RecordNoticePage
		reader.request("GET", inbox, nil, nil, 200, &page)
		var id string
		for _, item := range page.Data {
			if item.SchemaID != schemaID || item.RecordID != row.ID || item.Kind != kind {
				continue
			}
			if id != "" || item.ID == "" || item.Read != read {
				t.Fatalf("duplicate or invalid %s notification, want read=%t", kind, read)
			}
			id = item.ID
		}
		if id == "" {
			t.Fatalf("missing %s notification for the managed record", kind)
		}
		return id
	}
	follow := path + "/follow"
	reader.request("PUT", follow, nil, nil, 204, nil)
	reader.request("PUT", follow, nil, nil, 204, nil)
	var subscription c.RecordFollow
	reader.request("GET", follow, nil, nil, 200, &subscription)
	if !subscription.Following {
		t.Fatal("record follow was not persisted")
	}
	update := c.WriteRequest{Values: map[string]json.RawMessage{title: raw("Ready")}}
	original := match(row.ETag)
	admin.request("PATCH", path, update, original, 200, &row)
	admin.request("PATCH", path, update, original, 412, nil)
	updateID := notice("record_updated", false)
	mark := inbox + "/record_updated/" + schemaID + "/" + row.ID + "/" + updateID
	admin.request("PUT", mark, nil, nil, 404, nil)
	reader.request("PUT", mark, nil, nil, 204, nil)
	reader.request("DELETE", follow, nil, nil, 204, nil)
	admin.request("PATCH", path, c.WriteRequest{Values: map[string]json.RawMessage{title: raw("Revised")}}, match(row.ETag), 200, &row)
	if notice("record_updated", true) != updateID {
		t.Fatal("unfollowing did not preserve the original read notification")
	}

	thread := path + "/comments"
	var parent, reply c.RecordComment
	reader.request("POST", thread, map[string]string{"body": "Review", "requestId": c.NewID()}, nil, 201, &parent)
	if parent.Author != recipientID || !parent.Editable || parent.ETag == "" {
		t.Fatal("comment did not belong to the signed-in reader")
	}
	edit := map[string]string{"body": "Please review"}
	comment := thread + "/" + parent.ID
	admin.request("PATCH", comment, edit, match(parent.ETag), 404, nil)
	reader.request("PATCH", comment, edit, match(parent.ETag), 204, nil)
	reader.request("PATCH", comment, map[string]string{"body": "Stale edit"}, match(parent.ETag), 412, nil)
	var comments c.RecordCommentPage
	admin.request("GET", thread, nil, nil, 200, &comments)
	if len(comments.Data) != 1 || comments.Data[0].Body != edit["body"] || comments.Data[0].Editable || comments.Data[0].ETag == parent.ETag {
		t.Fatal("comment edit or author-only access did not survive rereading")
	}
	admin.request("POST", thread, map[string]string{"body": "Reviewed", "parentId": parent.ID, "requestId": c.NewID()}, nil, 201, &reply)
	replies := path + "/comment-replies"
	var unread struct {
		Data   []struct{ ID string }
		Unread int
	}
	reader.request("GET", replies, nil, nil, 200, &unread)
	if reply.ParentID != parent.ID || unread.Unread != 1 || len(unread.Data) != 1 || unread.Data[0].ID != reply.ID || notice("comment_reply", false) != reply.ID {
		t.Fatal("reply did not reach the parent author")
	}
	reader.request("PUT", replies+"/"+reply.ID, nil, nil, 204, nil)
	reader.request("GET", replies, nil, nil, 200, &unread)
	if unread.Unread != 0 || len(unread.Data) != 0 || notice("comment_reply", true) != reply.ID {
		t.Fatal("record and inbox disagreed after marking the reply read")
	}

	approvals := path + "/approvals"
	// The administrator can read the record but is outside the reader's shared group.
	reader.request("POST", approvals, map[string]string{"assignee": reply.Author}, nil, 403, nil)
	submit := map[string]string{"assignee": recipientID}
	admin.request("POST", approvals, submit, nil, 204, nil)
	admin.request("POST", approvals, submit, nil, 409, nil)
	type approval struct {
		ID, ETag, Assignee, SubmittedBy, State, Note, DecidedAt string
		CanDecide                                               bool
	}
	task := func(client *publicSecurityHTTP) approval {
		t.Helper()
		var page struct{ Data []approval }
		client.request("GET", approvals, nil, nil, 200, &page)
		if len(page.Data) != 1 {
			t.Fatalf("got %d ordinary approvals, want one", len(page.Data))
		}
		return page.Data[0]
	}
	pending := task(&reader)
	if pending.ID == "" || pending.ETag == "" || pending.State != "pending" || !pending.CanDecide ||
		pending.Assignee != recipientID || pending.SubmittedBy != reply.Author || task(&admin).CanDecide {
		t.Fatal("ordinary approval participants or decision rights were incorrect")
	}
	target := approvals + "/" + pending.ID
	approve := map[string]string{"decision": "approve", "note": "Verified"}
	admin.request("PUT", target, approve, match(pending.ETag), 404, nil)
	reader.request("PUT", target, approve, match(pending.ETag), 204, nil)
	reader.request("PUT", target, map[string]string{"decision": "return", "note": "Stale decision"}, match(pending.ETag), 412, nil)
	final := task(&admin)
	if final.ID != pending.ID || final.State != "approved" || final.Note != approve["note"] || final.DecidedAt == "" ||
		final.ETag == "" || final.ETag == pending.ETag || task(&reader).CanDecide {
		t.Fatal("ordinary approval did not preserve the authorized decision")
	}
}
