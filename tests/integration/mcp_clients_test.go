package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	data "github.com/wuhy80/AgentForge-Ontology/services/data"
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
	gateway "github.com/wuhy80/AgentForge-Ontology/services/mcp"
	metadata "github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

// Actual installed DSH Cordis plugin and independent TypeScript MCP client,
// against real identity, OPA, typed tables, execution store and Docker runners.
// No model inference, existing account, production service or credential file.
func TestMCPRealClientsSessionsAndOPAEndToEnd(t *testing.T) {
	mdsn, ddsn, edsn := os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"), os.Getenv("ONTOLOGY_TEST_EXECUTION_DSN")
	opa, installed := os.Getenv("ONTOLOGY_TEST_OPA_URL"), os.Getenv("ONTOLOGY_TEST_DSH_PACKAGE")
	if mdsn == "" || ddsn == "" || edsn == "" || opa == "" || installed == "" || os.Getenv("EXECUTION_TEST_DOCKER") != "1" {
		t.Skip("set isolated three ONTOLOGY_TEST_*_DSN values, ONTOLOGY_TEST_OPA_URL, ONTOLOGY_TEST_DSH_PACKAGE and EXECUTION_TEST_DOCKER=1")
	}
	if !filepath.IsAbs(installed) {
		t.Fatal("ONTOLOGY_TEST_DSH_PACKAGE must point to the installed dsh package.json")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	open := func(dsn string) *storage.Engine {
		e, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn, MaxOpen: 10, MaxIdle: 3})
		if err != nil {
			t.Fatal("open isolated MCP client database")
		}
		t.Cleanup(func() { _ = e.Close() })
		return e
	}
	me, de, ee := open(mdsn), open(ddsn), open(edsn)
	for _, set := range []struct {
		e          *storage.Engine
		name       string
		migrations []storage.Migration
	}{
		{me, "metadata", append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)},
		{de, "data", data.Migrations}, {ee, "execution", execution.Migrations},
	} {
		if storage.Migrate(ctx, set.e.DB(), set.name, set.migrations) != nil {
			t.Fatal("explicit isolated MCP fixture migration")
		}
	}
	tenant, foreign := "mcp-clients-"+c.NewID(), "mcp-foreign-"+c.NewID()
	t.Cleanup(func() {
		for _, id := range []string{tenant, foreign} {
			cleanupOntologyTenant(t, me, de, id)
			for _, table := range []string{"af_data_record_history", "af_data_record_lifecycles", "af_data_record_lifecycle_runs"} {
				if _, err := de.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", id); err != nil {
					t.Error("clean MCP data evidence")
				}
			}
			for _, table := range []string{"af_execution_invocations", "af_execution_job_admissions"} {
				if _, err := ee.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", id); err != nil {
					t.Error("clean MCP execution evidence")
				}
			}
			for _, table := range []string{"af_identity_access_connections", "af_identity_oauth_codes", "af_identity_user_group_members", "af_identity_user_groups", "af_identity_sessions", "af_identity_audit", "af_identity_users", "af_identity_roles", "af_identity_tenants"} {
				if _, err := me.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", id); err != nil {
					t.Error("clean MCP fixture identity")
				}
			}
		}
	})
	const password = "McpRealClientsFixture!2026"
	accounts := identity.NewStore(me.DB(), &platform.OPAAuthorizer{URL: opa}, executionOrigin)
	for _, id := range []string{tenant, foreign} {
		if accounts.Bootstrap(ctx, id, "admin", password) != nil {
			t.Fatal("bootstrap isolated MCP client tenant")
		}
	}
	metaMux, execMux, mcpMux := http.NewServeMux(), http.NewServeMux(), http.NewServeMux()
	metaServer := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, true, accounts, metaMux))
	t.Cleanup(metaServer.Close)
	execServer := httptest.NewTLSServer(execMux)
	t.Cleanup(execServer.Close)
	mcpServer := httptest.NewServer(mcpMux)
	t.Cleanup(mcpServer.Close)
	if accounts.ConfigureExternal(mcpServer.URL, mcpServer.URL+"/mcp") != nil {
		t.Fatal("configure isolated MCP resource")
	}
	checker := &platform.RemoteSessionChecker{URL: metaServer.URL, ServiceToken: serviceToken, Client: metaServer.Client()}
	authorizer := &platform.RemoteAuthorizer{URL: metaServer.URL, ServiceToken: serviceToken, Client: metaServer.Client()}
	dataServer := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, false, checker, data.NewHandler(data.Config{
		Engine: de, Authorizer: authorizer, SessionChecker: checker, MetadataURL: metaServer.URL, ExecutionURL: execServer.URL,
		ServiceToken: serviceToken, CursorSecret: cursorSecret, HTTPClient: metaServer.Client(),
	})))
	t.Cleanup(dataServer.Close)
	roots := x509.NewCertPool()
	for _, server := range []*httptest.Server{metaServer, dataServer, execServer} {
		roots.AddCert(server.Certificate())
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	metaMux.Handle("/metadata/auth/", accounts.NewHandler())
	metaMux.Handle("/metadata/admin/", accounts.NewHandler())
	metaMux.Handle("POST /internal/identity/session", executionInternal(serviceToken, func(w http.ResponseWriter, r *http.Request) {
		var check c.SessionCheck
		if json.NewDecoder(r.Body).Decode(&check) != nil {
			w.WriteHeader(400)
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
			w.WriteHeader(400)
			return
		}
		result, err := accounts.Authorize(r.Context(), check.Principal, check.Request)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, result)
	}))
	metadataApp := metadata.NewHandler(metadata.Config{Engine: me, Authorizer: accounts, SessionChecker: accounts, CallablePolicyReferences: accounts,
		DataURL: dataServer.URL, ExecutionURL: execServer.URL, ServiceToken: serviceToken, HTTPClient: client})
	metaMux.Handle("POST /internal/metadata/query-directory", metadata.NewQueryDirectoryHandler(serviceToken, accounts, metadataApp))
	metaMux.Handle("/", metadataApp)
	image := os.Getenv("ONTOLOGY_PYTHON_IMAGE")
	if image == "" {
		image = "python:3.12-alpine"
	}
	runner := &execution.DockerRunner{Isolation: "trusted", Image: image, Binary: os.Getenv("ONTOLOGY_DOCKER_BINARY"),
		JavaScriptImage: os.Getenv("ONTOLOGY_JAVASCRIPT_IMAGE"), GoImage: os.Getenv("ONTOLOGY_GO_IMAGE")}
	if _, err := runner.Ready(ctx); err != nil {
		t.Fatal("isolated Python image unavailable")
	}
	execMux.Handle("/", platform.ProtectSessionRoutes(serviceToken, false, checker, execution.NewHandler(execution.Config{
		Store: &execution.SQLStore{DB: ee.DB()}, Authorizer: authorizer, SessionChecker: checker,
		Metadata: &execution.RemoteMetadata{URL: metaServer.URL, ServiceToken: serviceToken, Client: client}, Runner: runner, ServiceToken: serviceToken,
	})))
	mcpApp, err := gateway.NewHandler(gateway.Config{MetadataURL: metaServer.URL, DataURL: dataServer.URL, ExecutionURL: execServer.URL,
		ResourceURL: mcpServer.URL + "/mcp", AuthIssuer: mcpServer.URL, SessionChecker: checker, HTTPClient: client})
	if err != nil {
		t.Fatal("create isolated MCP gateway")
	}
	var gatewayUnavailable atomic.Bool
	var protocolMu sync.Mutex
	protocols := map[string]string{}
	mcpMux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gatewayUnavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == "POST" && r.URL.Path == "/mcp" {
			raw, _ := io.ReadAll(io.LimitReader(r.Body, gateway.MaxRequestBytes+1))
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var request struct {
				Method string
				Params struct {
					Meta       map[string]json.RawMessage `json:"_meta"`
					ClientInfo struct{ Name string }
				}
			}
			if json.Unmarshal(raw, &request) == nil && (request.Method == "initialize" || request.Method == "server/discover") {
				clientName := request.Params.ClientInfo.Name
				var modernClient struct{ Name string }
				_ = json.Unmarshal(request.Params.Meta["io.modelcontextprotocol/clientInfo"], &modernClient)
				if modernClient.Name != "" {
					clientName = modernClient.Name
				}
				response := httptest.NewRecorder()
				mcpApp.ServeHTTP(response, r)
				var result struct {
					Result struct {
						ProtocolVersion   string
						SupportedVersions []string
					}
				}
				if response.Code == 200 && json.Unmarshal(response.Body.Bytes(), &result) == nil {
					version := result.Result.ProtocolVersion
					if request.Method == "server/discover" {
						_ = json.Unmarshal(request.Params.Meta["io.modelcontextprotocol/protocolVersion"], &version)
						if !slices.Contains(result.Result.SupportedVersions, version) {
							version = ""
						}
					}
					protocolMu.Lock()
					protocols[clientName] = version
					protocolMu.Unlock()
				}
				for key, values := range response.Header() {
					w.Header()[key] = values
				}
				w.WriteHeader(response.Code)
				_, _ = w.Write(response.Body.Bytes())
				return
			}
		}
		mcpApp.ServeHTTP(w, r)
	}))
	login := func(id, username string) (*executionHTTP, c.Session) {
		browser := &executionHTTP{t: t, client: client}
		var session c.Session
		headers := browser.request("POST", metaServer.URL+"/metadata/auth/login", c.LoginRequest{Tenant: id, Username: username, Password: password}, nil, 200, &session)
		response := http.Response{Header: headers}
		browser.cookies, browser.csrf = response.Cookies(), session.CSRFToken
		return browser, session
	}
	admin, _ := login(tenant, "admin")
	foreignAdmin, _ := login(foreign, "admin")
	var category, group c.Organization
	admin.request("POST", metaServer.URL+"/metadata/categories", map[string]string{"name": "MCP客户端验收"}, nil, 201, &category)
	admin.request("POST", metaServer.URL+"/metadata/groups", map[string]string{"name": "客户端隔离", "categoryId": category.ID}, nil, 201, &group)
	code, zone, secret, count, amount := c.NewID(), c.NewID(), c.NewID(), c.NewID(), c.NewID()
	definition := c.Definition{Kind: c.KindSchema, Name: "受限笔记", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
		{ID: code, Name: "公开编码", DataType: "string", Required: true}, {ID: zone, Name: "所属区域", DataType: "string", Required: true},
		{ID: secret, Name: "隐藏机密", DataType: "string", Nullable: true}, {ID: count, Name: "精确整数", DataType: "int64", Required: true},
		{ID: amount, Name: "精确金额", DataType: "decimal", Precision: 24, Scale: 3, Required: true},
	}}}
	model := publishExecutionDefinition(admin, metaServer.URL, category.ID, group.ID, definition)
	definition.ID, definition.Name = "", "未授权模型"
	hidden := publishExecutionDefinition(admin, metaServer.URL, category.ID, group.ID, definition)
	var foreignCategory, foreignGroup c.Organization
	foreignAdmin.request("POST", metaServer.URL+"/metadata/categories", map[string]string{"name": "另一租户"}, nil, 201, &foreignCategory)
	foreignAdmin.request("POST", metaServer.URL+"/metadata/groups", map[string]string{"name": "另组", "categoryId": foreignCategory.ID}, nil, 201, &foreignGroup)
	foreignModel := publishExecutionDefinition(foreignAdmin, metaServer.URL, foreignCategory.ID, foreignGroup.ID, definition)
	makeRow := func(browser *executionHTTP, schema, area string) c.Instance {
		var row c.Instance
		browser.request("POST", dataServer.URL+"/data/schemas/"+schema+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
			code: raw("客户端记录"), zone: raw(area), secret: raw("fixture-hidden-value"), count: raw("9007199254740993"), amount: raw("123456789012345678.901"),
		}}, nil, 201, &row)
		return row
	}
	visible, invisible := makeRow(admin, model.Definition.ID, "allowed"), makeRow(admin, model.Definition.ID, "hidden")
	foreignRow := makeRow(foreignAdmin, foreignModel.Definition.ID, "allowed")
	// Distinct endpoints expose direction errors and let us revoke only the
	// neighbor's query permission while the root and Link remain authorized.
	rank, tagZone, tagSecret := c.NewID(), c.NewID(), c.NewID()
	tags := publishExecutionDefinition(admin, metaServer.URL, category.ID, group.ID, c.Definition{Kind: c.KindSchema, Name: "验收标签", Schema: &c.Schema{
		Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{
			{ID: rank, Name: "标签序号", DataType: "int64", Required: true},
			{ID: tagZone, Name: "标签区域", DataType: "string", Required: true},
			{ID: tagSecret, Name: "标签机密", DataType: "string", Nullable: true},
		},
	}})
	makeTag := func(number, area string) string {
		var tag c.Instance
		admin.request("POST", dataServer.URL+"/data/schemas/"+tags.Definition.ID+"/instances", c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{
			rank: raw(number), tagZone: raw(area), tagSecret: raw("fixture-hidden-value"),
		}}, nil, 201, &tag)
		return tag.ID
	}
	firstTag, secondTag := makeTag("9007199254740993", "allowed"), makeTag("9007199254740994", "allowed")
	hiddenTag, hiddenParentTag := makeTag("9007199254740992", "hidden"), makeTag("9007199254740995", "allowed")
	temporal := mcpTemporalFixture{
		notes: model.Definition.ID, tags: tags.Definition.ID, rank: rank, amount: amount, secret: tagSecret,
		visible: visible.ID, invisible: invisible.ID, first: firstTag, second: secondTag, hidden: hiddenTag, hiddenParent: hiddenParentTag,
	}
	temporal.publish(admin, metaServer.URL, dataServer.URL, category.ID, group.ID)
	tagLink := publishExecutionDefinition(admin, metaServer.URL, category.ID, group.ID, c.Definition{Kind: c.KindLink, Name: "笔记标签", Link: &c.Link{
		SourceSchemaID: model.Definition.ID, TargetSchemaID: tags.Definition.ID, ForwardName: "标记", ReverseName: "所属笔记",
		Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
	}})
	relation := publishExecutionDefinition(admin, metaServer.URL, category.ID, group.ID, c.Definition{Kind: c.KindLink, Name: "验收引用", Link: &c.Link{
		SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID, ForwardName: "引用", ReverseName: "被引用",
		Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
	}})
	blockedRelation := publishExecutionDefinition(admin, metaServer.URL, category.ID, group.ID, c.Definition{Kind: c.KindLink, Name: "受限引用", Link: &c.Link{
		SourceSchemaID: model.Definition.ID, TargetSchemaID: model.Definition.ID, ForwardName: "受限正向", ReverseName: "受限反向",
		Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
	}})
	for _, edge := range []struct{ link, source, target string }{
		{relation.Definition.ID, visible.ID, visible.ID},
		{relation.Definition.ID, visible.ID, invisible.ID},
		{relation.Definition.ID, invisible.ID, visible.ID},
		{blockedRelation.Definition.ID, visible.ID, visible.ID},
		{tagLink.Definition.ID, visible.ID, firstTag},
		{tagLink.Definition.ID, visible.ID, secondTag},
		{tagLink.Definition.ID, visible.ID, hiddenTag},
		{tagLink.Definition.ID, invisible.ID, hiddenParentTag},
	} {
		admin.request("POST", dataServer.URL+"/data/links/"+edge.link+"/instances", c.LinkWriteRequest{SourceID: edge.source, TargetID: edge.target}, nil, 201, nil)
	}
	actions := []map[string]string{}
	for _, runtime := range []c.ScriptRuntime{
		{Language: "python", Entrypoint: "main", TimeoutSeconds: 5, Source: "def main(inputs):\n    return {'字符数': str(len(inputs['正文']))}\n"},
		{Language: "javascript", Entrypoint: "main", TimeoutSeconds: 5, Source: "function main(inputs) { return {字符数: String([...inputs['正文']].length)}; }"},
		{Language: "go", Entrypoint: "Main", TimeoutSeconds: 30, Source: "package main\nimport \"strconv\"\nfunc Main(inputs map[string]any) (map[string]any, error) { return map[string]any{\"字符数\": strconv.Itoa(len([]rune(inputs[\"正文\"].(string))))}, nil }\n"},
	} {
		action := publishExecutionDefinition(admin, metaServer.URL, category.ID, group.ID, c.Definition{Kind: c.KindAction, Name: runtime.Language + "字符计数", Action: &c.Callable{
			Input: []c.Property{{Name: "正文", DataType: "string", Required: true}}, Output: []c.Property{{Name: "字符数", DataType: "int64", Required: true}},
			SideEffects: "none", Runtime: &runtime,
		}})
		actions = append(actions, map[string]string{"language": runtime.Language, "id": action.Definition.ID,
			"input": action.Definition.Action.Input[0].ID, "output": action.Definition.Action.Output[0].ID})
	}
	var role c.Role
	var user c.User
	admin.request("POST", metaServer.URL+"/metadata/admin/roles", c.RoleInput{Name: "MCP受限用户"}, nil, 201, &role)
	admin.request("POST", metaServer.URL+"/metadata/admin/users", c.UserInput{Username: "limited", Password: password, DisplayName: "客户端用户", Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &user)
	var policy c.PolicyRecord
	admin.request("GET", metaServer.URL+"/metadata/admin/policy", nil, nil, 200, &policy)
	rules := append([]c.PermissionRule(nil), policy.Current.Rules...)
	rules = append(rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "definition.read", ResourceID: "*"})
	for _, op := range []string{"instance.query", "instance.read"} {
		rules = append(rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: op, ResourceID: model.Definition.ID,
			ReadFields: []string{code, zone, count, amount}, RowFilter: &c.Expression{Op: "eq", Field: zone, Value: raw("allowed")}})
	}
	rules = append(rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "link.query", ResourceID: relation.Definition.ID})
	rules = append(rules,
		c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "link.query", ResourceID: tagLink.Definition.ID},
		c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "link.query", ResourceID: temporal.link},
		// Reverse via reads the tag anchor under the same row and column policy.
		c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.read", ResourceID: tags.Definition.ID,
			ReadFields: []string{rank, tagZone}, RowFilter: &c.Expression{Op: "eq", Field: tagZone, Value: raw("allowed")}},
		c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: tags.Definition.ID,
			ReadFields: []string{rank, tagZone}, RowFilter: &c.Expression{Op: "eq", Field: tagZone, Value: raw("allowed")}},
	)
	for _, action := range actions {
		rules = append(rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "action.invoke", ResourceID: action["id"]})
	}
	savePolicy := func(next []c.PermissionRule) {
		var latest c.PolicyRecord
		admin.request("GET", metaServer.URL+"/metadata/admin/policy", nil, nil, 200, &latest)
		headers := admin.request("PUT", metaServer.URL+"/metadata/admin/policy", c.PermissionPolicy{Rules: next}, map[string]string{"If-Match": `"` + latest.ETag + `"`}, 200, nil)
		admin.request("POST", metaServer.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	}
	savePolicy(rules)
	var credential c.AccessConnectionCreated
	var credentialOwner *executionHTTP
	createCredential := func() {
		credentialOwner, _ = login(tenant, "limited")
		credentialOwner.request("POST", metaServer.URL+"/metadata/auth/connections", c.AccessConnectionInput{Name: "隔离真实MCP客户端", Scopes: []string{gateway.ScopeDiscover, gateway.ScopeQuery, gateway.ScopeInvoke}, ExpiresInSeconds: 3600}, nil, 201, &credential)
	}
	createCredential()
	var direct c.QueryResult
	credentialOwner.request("POST", dataServer.URL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: model.Definition.ID}, Select: []string{code, count, amount}, Page: c.Page{Limit: 10}}, nil, 200, &direct)
	if len(direct.Data) != 1 || direct.Data[0].ID != visible.ID || string(direct.Data[0].Values[count]) != `"9007199254740993"` || string(direct.Data[0].Values[amount]) != `"123456789012345678.901"` {
		t.Fatal("direct public Data query fixture differs from MCP client expectations")
	}
	for _, tc := range []struct {
		operator string
		want     []string
	}{{"exists", []string{firstTag, secondTag}}, {"not_exists", []string{hiddenParentTag}}} {
		var result c.QueryResult
		credentialOwner.request("POST", dataServer.URL+"/data/query", c.QuerySpec{
			From: c.Source{SchemaID: tags.Definition.ID}, Select: []string{rank}, OrderBy: []c.Order{{Field: rank, Direction: "asc"}}, Page: c.Page{Limit: 10},
			Relation: &c.RelationFilter{LinkID: tagLink.Definition.ID, Direction: "in", Operator: tc.operator,
				Where: &c.Expression{Op: "eq", Field: amount, Value: raw("123456789012345678.901")}},
		}, nil, 200, &result)
		if result.HasMore || len(result.Data) != len(tc.want) {
			t.Fatalf("unexpected direct Data relation page for %s", tc.operator)
		}
		for i, id := range tc.want {
			if result.Data[i].ID != id {
				t.Fatalf("unexpected direct Data relation identity for %s", tc.operator)
			}
		}
	}
	temporalCases := temporal.direct(t, credentialOwner, dataServer.URL)
	node := os.Getenv("ONTOLOGY_TEST_NODE")
	if node == "" {
		node = "node"
	}
	command := exec.CommandContext(ctx, node, filepath.Join("..", "..", "scripts", "mcp-real-clients.mjs"))
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal("create MCP client input")
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal("create MCP client output")
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if command.Start() != nil {
		t.Fatal("start real Node MCP clients")
	}
	defer func() {
		_ = stdin.Close()
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	encoder := json.NewEncoder(stdin)
	if encoder.Encode(map[string]any{"dshPackage": installed, "endpoint": mcpServer.URL + "/mcp", "token": credential.AccessToken,
		"category": category.ID, "schema": model.Definition.ID, "hiddenSchema": hidden.Definition.ID, "code": code, "secret": secret,
		"count": count, "amount": amount, "secretValue": "fixture-hidden-value", "visible": visible.ID, "invisible": invisible.ID,
		"foreignSchema": foreignModel.Definition.ID, "foreignRow": foreignRow.ID,
		"temporal": temporalCases,
		"tags": map[string]string{"schema": tags.Definition.ID, "link": tagLink.Definition.ID, "rank": rank, "secret": tagSecret,
			"first": firstTag, "second": secondTag, "hiddenParent": hiddenParentTag},
		"actions": actions, "relation": relation.Definition.ID, "blockedRelation": blockedRelation.Definition.ID}) != nil {
		t.Fatal("configure real MCP client fixture")
	}
	complete := false
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		var event struct {
			Event    string         `json:"event"`
			Checks   int            `json:"checks"`
			Temporal map[string]int `json:"temporal"`
			DSH, SDK string
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			t.Fatal("real MCP client emitted non-protocol output (redacted)")
		}
		response := map[string]any{"ok": true}
		switch event.Event {
		case "interrupt-gateway":
			gatewayUnavailable.Store(true)
		case "restore-gateway":
			gatewayUnavailable.Store(false)
		case "revoke-temporal-link":
			savePolicy(slices.DeleteFunc(slices.Clone(rules), func(rule c.PermissionRule) bool {
				return rule.RoleID == role.ID && rule.Operation == "link.query" && rule.ResourceID == temporal.link
			}))
			response["temporal"] = recheckMCPTemporal(credentialOwner, dataServer.URL, temporalCases, 403, tagLink.Definition.ID)
		case "revoke-neighbor":
			// Start from the original policy, restoring the Link independently.
			savePolicy(slices.DeleteFunc(slices.Clone(rules), func(rule c.PermissionRule) bool {
				return rule.RoleID == role.ID && rule.Operation == "instance.query" && rule.ResourceID == tags.Definition.ID
			}))
			response["temporal"] = recheckMCPTemporal(credentialOwner, dataServer.URL, temporalCases, 403, "")
		case "revoke-policy":
			savePolicy(slices.DeleteFunc(append([]c.PermissionRule(nil), rules...), func(rule c.PermissionRule) bool { return rule.RoleID == role.ID }))
		case "restore-policy":
			savePolicy(rules)
			response["temporal"] = recheckMCPTemporal(credentialOwner, dataServer.URL, temporalCases, 200, "")
		case "revoke-credential":
			credentialOwner.request("DELETE", metaServer.URL+"/metadata/auth/connections/"+credential.Connection.ID, nil, nil, 204, nil)
		case "rotate-credential":
			createCredential()
			response["token"] = credential.AccessToken
		case "complete":
			// Per client: 20 temporal cases, 3 queries under each of 3
			// policy changes, and a non-temporal control after Link revocation.
			const temporalChecks = 20 + 3*3 + 1
			if event.Temporal["dsh"] != temporalChecks || event.Temporal["typescript"] != temporalChecks ||
				event.Checks < 146+2*temporalChecks || event.DSH == "" || event.SDK == "" {
				t.Fatal("incomplete real-client evidence")
			}
			t.Logf("DSH MCP client %s, independent TypeScript client %s: %d checks", event.DSH, event.SDK, event.Checks)
			complete = true
			continue
		default:
			t.Fatal("unknown MCP client fixture event")
		}
		if encoder.Encode(response) != nil {
			t.Fatal("reply to MCP client fixture")
		}
	}
	_ = stdin.Close()
	err = command.Wait()
	if err != nil || scanner.Err() != nil || !complete {
		// Driver suppresses error bodies and credentials; no stderr echo here.
		t.Fatal("real MCP client verification failed; driver stage: " + safeMCPDriverStage(stderr.String()))
	}
	protocolMu.Lock()
	defer protocolMu.Unlock()
	for _, clientName := range []string{"dsh-mcp-client", "ontology-typescript-client-acceptance"} {
		if !slices.Contains([]string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"}, protocols[clientName]) {
			t.Errorf("client %s did not negotiate supported protocol", clientName)
		}
		t.Logf("actual %s discovery/initialize negotiated MCP %s", clientName, protocols[clientName])
	}
	credentialOwner.request("DELETE", metaServer.URL+"/metadata/auth/connections/"+credential.Connection.ID, nil, nil, 204, nil)
}

func safeMCPDriverStage(stderr string) string {
	for _, stage := range []string{"startup", "baseline", "relation-filters", "temporal", "service-outage", "temporal-link-revocation", "neighbor-revocation", "policy-revocation", "policy-restoration", "credential-revocation", "credential-rotation", "done"} {
		if bytes.Contains([]byte(stderr), []byte("verification failed at "+stage+"\n")) {
			return stage
		}
	}
	return "startup (details redacted)"
}
