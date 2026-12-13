package integration_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
	metadata "github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

// Actual TCP forwarding, not a Data/SQL stub. Disconnecting closes live pooled
// connections and rejects new ones while keeping the isolated source intact.
type permissionSourceProxy struct {
	listener    net.Listener
	target      string
	blocked     atomic.Bool
	mu          sync.Mutex
	connections map[net.Conn]bool
}

func newPermissionSourceProxy(t *testing.T, target string) *permissionSourceProxy {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &permissionSourceProxy{listener: listener, target: target, connections: map[net.Conn]bool{}}
	go func() {
		for {
			incoming, err := listener.Accept()
			if err != nil {
				return
			}
			if p.blocked.Load() {
				_ = incoming.Close()
				continue
			}
			outgoing, err := net.DialTimeout("tcp", target, 3*time.Second)
			if err != nil {
				_ = incoming.Close()
				continue
			}
			p.mu.Lock()
			if p.blocked.Load() {
				p.mu.Unlock()
				_ = incoming.Close()
				_ = outgoing.Close()
				continue
			}
			p.connections[incoming], p.connections[outgoing] = true, true
			p.mu.Unlock()
			go func() {
				defer func() {
					_ = incoming.Close()
					_ = outgoing.Close()
					p.mu.Lock()
					delete(p.connections, incoming)
					delete(p.connections, outgoing)
					p.mu.Unlock()
				}()
				done := make(chan struct{})
				go func() { _, _ = io.Copy(outgoing, incoming); close(done) }()
				_, _ = io.Copy(incoming, outgoing)
				_ = incoming.Close()
				_ = outgoing.Close()
				<-done
			}()
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); p.disconnect(true) })
	return p
}
func (p *permissionSourceProxy) disconnect(block bool) {
	p.blocked.Store(block)
	p.mu.Lock()
	for connection := range p.connections {
		_ = connection.Close()
	}
	p.mu.Unlock()
}
func (p *permissionSourceProxy) port() int { return p.listener.Addr().(*net.TCPAddr).Port }

type permissionDeliveryRunner struct {
	*execution.DockerRunner
	gate      atomic.Bool
	calls     atomic.Int32
	completed chan struct{}
	release   chan struct{}
}

func (r *permissionDeliveryRunner) Run(ctx context.Context, runtime *c.ScriptRuntime, input map[string]json.RawMessage, image string) (map[string]json.RawMessage, error) {
	r.calls.Add(1)
	result, err := r.DockerRunner.Run(ctx, runtime, input, image)
	if err == nil && r.gate.CompareAndSwap(true, false) {
		close(r.completed)
		select {
		case <-r.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return result, err
}

func TestPermissionAcceptanceSessionsSourcesAndTasks(t *testing.T) {
	mdsn, ddsn, edsn, opa := os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"), os.Getenv("ONTOLOGY_TEST_EXECUTION_DSN"), os.Getenv("ONTOLOGY_TEST_OPA_URL")
	myDSN, pgDSN := os.Getenv("ONTOLOGY_TEST_AUTH_MYSQL_SOURCE_DSN"), os.Getenv("ONTOLOGY_TEST_AUTH_POSTGRES_SOURCE_DSN")
	if mdsn == "" || ddsn == "" || edsn == "" || opa == "" || myDSN == "" || pgDSN == "" || os.Getenv("EXECUTION_TEST_DOCKER") != "1" {
		t.Skip("set isolated service DSNs/OPA, ONTOLOGY_TEST_AUTH_MYSQL_SOURCE_DSN, ONTOLOGY_TEST_AUTH_POSTGRES_SOURCE_DSN and EXECUTION_TEST_DOCKER=1")
	}
	jobConfig, err := mysql.ParseDSN(edsn)
	if err != nil || !strings.HasPrefix(jobConfig.DBName, "security_auth_execution_") {
		t.Fatal("permission acceptance requires its own security_auth_execution_ database; never share a Worker queue with another test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	open := func(dsn string) *storage.Engine {
		engine, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn, MaxOpen: 12, MaxIdle: 3})
		if err != nil {
			t.Fatal("open permission acceptance store")
		}
		t.Cleanup(func() { _ = engine.Close() })
		return engine
	}
	me, de, ee := open(mdsn), open(ddsn), open(edsn)
	for _, set := range []struct {
		engine     *storage.Engine
		name       string
		migrations []storage.Migration
	}{{me, "metadata", append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)}, {de, "data", data.Migrations}, {ee, "execution", execution.Migrations}} {
		if storage.Migrate(ctx, set.engine.DB(), set.name, set.migrations) != nil {
			t.Fatal("explicit isolated permission migration")
		}
	}
	var existingJobs int
	if ee.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM af_execution_invocations").Scan(&existingJobs) != nil || existingJobs != 0 {
		t.Fatal("permission acceptance requires an empty, exclusive execution queue")
	}
	myConfig, err := mysql.ParseDSN(myDSN)
	if err != nil || myConfig.Net != "tcp" || !strings.HasPrefix(myConfig.DBName, "security_auth_") {
		t.Fatal("permission source must be an explicit security_auth_ MySQL database")
	}
	myHost, _, err := net.SplitHostPort(myConfig.Addr)
	if err != nil || myHost != "127.0.0.1" {
		t.Fatal("permission source must use loopback")
	}
	pgInput := crossLinkPostgresSource(t, pgDSN)
	if !strings.HasPrefix(pgInput.Database, "security_auth_") {
		t.Fatal("permission source must be an explicit security_auth_ PostgreSQL database")
	}
	my, err := sql.Open("mysql", myDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = my.Close() })
	pg, err := sql.Open("pgx", pgDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	myProxy, pgProxy := newPermissionSourceProxy(t, myConfig.Addr), newPermissionSourceProxy(t, net.JoinHostPort(pgInput.Host, strconv.Itoa(pgInput.Port)))
	network, err := data.ParseSourceNetworkPolicy(fmt.Sprintf(`[{"cidr":"127.0.0.1/32","ports":[%d,%d],"allowInsecureTLS":true}]`, myProxy.port(), pgProxy.port()))
	if err != nil {
		t.Fatal(err)
	}
	tenant, foreign := "auth-accept-"+c.NewID(), "auth-other-"+c.NewID()
	t.Cleanup(func() {
		for _, id := range []string{tenant, foreign} {
			cleanupOntologyTenant(t, me, de, id)
			for _, table := range []string{"af_data_sources", "af_data_record_history"} {
				if _, err := de.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", id); err != nil {
					t.Error("cleanup permission data")
				}
			}
			for _, table := range []string{"af_execution_invocations", "af_execution_job_admissions"} {
				if _, err := ee.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", id); err != nil {
					t.Error("cleanup permission tasks")
				}
			}
			for _, table := range []string{"af_identity_user_group_members", "af_identity_user_groups", "af_identity_sessions", "af_identity_audit", "af_identity_users", "af_identity_roles", "af_identity_tenants"} {
				if _, err := me.DB().Exec("DELETE FROM "+table+" WHERE tenant_id=?", id); err != nil {
					t.Error("cleanup permission identities")
				}
			}
		}
	})
	const password = "PermissionAcceptanceFixture!2026"
	accounts := identity.NewStore(me.DB(), &platform.OPAAuthorizer{URL: opa}, executionOrigin)
	for _, id := range []string{tenant, foreign} {
		if accounts.Bootstrap(ctx, id, "admin", password) != nil {
			t.Fatal("bootstrap permission fixture")
		}
	}
	metaMux, execMux := http.NewServeMux(), http.NewServeMux()
	meta := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, true, accounts, metaMux))
	t.Cleanup(meta.Close)
	execServer := httptest.NewTLSServer(execMux)
	t.Cleanup(execServer.Close)
	checker := &platform.RemoteSessionChecker{URL: meta.URL, ServiceToken: serviceToken, Client: meta.Client()}
	authorizer := &platform.RemoteAuthorizer{URL: meta.URL, ServiceToken: serviceToken, Client: meta.Client()}
	dataServer := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, false, checker, data.NewHandler(data.Config{Engine: de, Authorizer: authorizer, SessionChecker: checker, MetadataURL: meta.URL, ExecutionURL: execServer.URL, ServiceToken: serviceToken, CursorSecret: cursorSecret, DataSourceKey: cursorSecret, SourceNetworkPolicy: network, HTTPClient: meta.Client()})))
	t.Cleanup(dataServer.Close)
	roots := x509.NewCertPool()
	for _, server := range []*httptest.Server{meta, dataServer, execServer} {
		roots.AddCert(server.Certificate())
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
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
	metaApp := metadata.NewHandler(metadata.Config{Engine: me, Authorizer: accounts, SessionChecker: accounts, CallablePolicyReferences: accounts, DataURL: dataServer.URL, ExecutionURL: execServer.URL, ServiceToken: serviceToken, HTTPClient: client})
	metaMux.Handle("POST /internal/metadata/query-directory", metadata.NewQueryDirectoryHandler(serviceToken, accounts, metaApp))
	metaMux.Handle("/", metaApp)
	image := os.Getenv("ONTOLOGY_PYTHON_IMAGE")
	if image == "" {
		image = "python:3.12-alpine"
	}
	runner := &permissionDeliveryRunner{DockerRunner: &execution.DockerRunner{Isolation: "trusted", Image: image, Binary: os.Getenv("ONTOLOGY_DOCKER_BINARY")}}
	if _, err := runner.Ready(ctx); err != nil {
		t.Fatal("Python runner unavailable")
	}
	execConfig := execution.Config{ExternalWorkers: true, Store: &execution.SQLStore{DB: ee.DB()}, Authorizer: authorizer, SessionChecker: checker, Metadata: &execution.RemoteMetadata{URL: meta.URL, ServiceToken: serviceToken, Client: client}, Runner: runner, ServiceToken: serviceToken, MaxConcurrent: 1}
	execMux.Handle("/", platform.ProtectSessionRoutes(serviceToken, false, checker, execution.NewHandler(execConfig)))
	login := func(id, name string) *executionHTTP {
		browser := &executionHTTP{t: t, client: client}
		var session c.Session
		headers := browser.request("POST", meta.URL+"/metadata/auth/login", c.LoginRequest{Tenant: id, Username: name, Password: password}, nil, 200, &session)
		response := http.Response{Header: headers}
		browser.cookies, browser.csrf = response.Cookies(), session.CSRFToken
		return browser
	}
	admin, outsider := login(tenant, "admin"), login(foreign, "admin")
	var category, group c.Organization
	admin.request("POST", meta.URL+"/metadata/categories", map[string]string{"name": "权限联合验收"}, nil, 201, &category)
	admin.request("POST", meta.URL+"/metadata/groups", map[string]string{"name": "隔离映射", "categoryId": category.ID}, nil, 201, &group)
	publish := func(definition c.Definition) c.CurrentDefinition {
		return publishExecutionDefinition(admin, meta.URL, category.ID, group.ID, definition)
	}
	execSQL := func(db *sql.DB, statement string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal("isolated source fixture SQL failed")
		}
	}
	suffix := strings.ReplaceAll(c.NewID(), "-", "")[:18]
	myTable, pgTable, myEdges, pgEdges := "auth_mysql_"+suffix, "auth_postgres_"+suffix, "auth_back_"+suffix, "auth_forward_"+suffix
	for _, spec := range []struct {
		db    *sql.DB
		table string
		ddl   string
	}{{my, myTable, "tenant VARCHAR(128) COLLATE utf8mb4_bin NOT NULL,id BIGINT NOT NULL,label VARCHAR(40) NOT NULL,region VARCHAR(20) NOT NULL,secret VARCHAR(40) NOT NULL,PRIMARY KEY(tenant,id)"}, {pg, pgTable, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,label VARCHAR(40) NOT NULL,region VARCHAR(20) NOT NULL,secret VARCHAR(40) NOT NULL,PRIMARY KEY(tenant,id)"}, {my, myEdges, "tenant VARCHAR(128) COLLATE utf8mb4_bin NOT NULL,l BIGINT NOT NULL,r BIGINT NOT NULL,PRIMARY KEY(tenant,l,r),KEY reverse_key(tenant,r,l)"}, {pg, pgEdges, "tenant VARCHAR(128) NOT NULL,l BIGINT NOT NULL,r BIGINT NOT NULL,PRIMARY KEY(tenant,l,r)"}} {
		execSQL(spec.db, "CREATE TABLE "+spec.table+" ("+spec.ddl+")")
		db, table := spec.db, spec.table
		t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS " + table) })
	}
	execSQL(pg, "CREATE INDEX auth_reverse_"+suffix+" ON "+pgEdges+" (tenant,r,l)")
	execSQL(my, "INSERT INTO "+myTable+" VALUES (?,1,'甲','allowed','mysql-secret'),(?,2,'乙','allowed','mysql-secret'),(?,3,'隐藏','hidden','mysql-secret'),(?,1,'外租户','allowed','foreign-secret')", tenant, tenant, tenant, foreign)
	execSQL(pg, "INSERT INTO "+pgTable+" VALUES ($1,11,'中间甲','allowed','postgres-secret'),($1,12,'中间隐藏','hidden','postgres-secret'),($1,13,'中间乙','allowed','postgres-secret'),($2,11,'外租户','allowed','foreign-secret')", tenant, foreign)
	execSQL(pg, "INSERT INTO "+pgEdges+" VALUES ($1,1,11),($1,1,13),($1,2,12),($1,3,11),($2,1,11)", tenant, foreign)
	execSQL(my, "INSERT INTO "+myEdges+" VALUES (?,11,2),(?,13,1),(?,12,2),(?,11,1)", tenant, tenant, tenant, foreign)
	var mySource, pgSource c.DataSource
	myInput := c.DataSourceInput{Name: "MySQL权限来源", Driver: "mysql", Host: "127.0.0.1", Port: myProxy.port(), Database: myConfig.DBName, Username: myConfig.User, Password: &myConfig.Passwd, TLSMode: "disable", TenantIsolation: "column", Enabled: true}
	pgInput.Name, pgInput.Port = "PostgreSQL权限来源", pgProxy.port()
	admin.request("POST", dataServer.URL+"/data/sources", myInput, nil, 201, &mySource)
	admin.request("POST", dataServer.URL+"/data/sources", pgInput, nil, 201, &pgSource)
	model := func(source c.DataSource, table, name string) c.CurrentDefinition {
		properties := []c.Property{}
		for _, field := range []struct{ column, name string }{{"label", "名称"}, {"region", "区域"}, {"secret", "隐藏字段"}} {
			properties = append(properties, c.Property{ID: c.NewID(), Name: field.name, DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: field.column}})
		}
		return publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single", StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Table: table, IDColumn: "id", TenantColumn: "tenant"}, Properties: properties}})
	}
	root, mid := model(mySource, myTable, "外部根"), model(pgSource, pgTable, "外部中间")
	ungranted := model(mySource, myTable, "同表未授权模型")
	link := func(source c.DataSource, table, name, from, to string) c.CurrentDefinition {
		return publish(c.Definition{Kind: c.KindLink, Name: name, Link: &c.Link{SourceSchemaID: from, TargetSchemaID: to, ForwardName: name, ReverseName: "反向" + name, Cardinality: "N:M", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "junction", DataSourceID: source.ID, Table: table, TenantColumn: "tenant", SourceColumn: "l", TargetColumn: "r"}}})
	}
	forward, back := link(pgSource, pgEdges, "跨源前往", root.Definition.ID, mid.Definition.ID), link(mySource, myEdges, "跨源返回", mid.Definition.ID, root.Definition.ID)
	fn := publish(c.Definition{Kind: c.KindFunction, Name: "受权后台计算", Function: &c.Callable{SideEffects: "none", Output: []c.Property{{Name: "结果", DataType: "string", Required: true}}, Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 15, Source: "def main(inputs):\n    return {'结果': 'private-task-result'}\n"}}})
	var role c.Role
	var user c.User
	admin.request("POST", meta.URL+"/metadata/admin/roles", c.RoleInput{Name: "联合验收读者"}, nil, 201, &role)
	admin.request("POST", meta.URL+"/metadata/admin/users", c.UserInput{Username: "reader", DisplayName: "受限读者", Password: password, Enabled: true, RoleIDs: []string{role.ID}}, nil, 201, &user)
	var policy c.PolicyRecord
	admin.request("GET", meta.URL+"/metadata/admin/policy", nil, nil, 200, &policy)
	rules := append([]c.PermissionRule(nil), policy.Current.Rules...)
	for _, op := range []string{"organization.read", "definition.read"} {
		rules = append(rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Operation: op, ResourceID: "*", Effect: "allow"})
	}
	for _, current := range []c.CurrentDefinition{root, mid} {
		for _, op := range []string{"instance.query", "instance.read"} {
			rules = append(rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Operation: op, ResourceID: current.Definition.ID, Effect: "allow", ReadFields: []string{current.Definition.Schema.Properties[0].ID}, RowFilter: &c.Expression{Op: "eq", Field: current.Definition.Schema.Properties[1].ID, Value: raw("allowed")}})
		}
	}
	for _, current := range []c.CurrentDefinition{forward, back} {
		rules = append(rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Operation: "link.query", ResourceID: current.Definition.ID, Effect: "allow"})
	}
	rules = append(rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Operation: "function.invoke", ResourceID: fn.Definition.ID, Effect: "allow"})
	savePolicy := func(next []c.PermissionRule) {
		var latest c.PolicyRecord
		admin.request("GET", meta.URL+"/metadata/admin/policy", nil, nil, 200, &latest)
		headers := admin.request("PUT", meta.URL+"/metadata/admin/policy", c.PermissionPolicy{Rules: next}, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 200, nil)
		admin.request("POST", meta.URL+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
	}
	savePolicy(rules)
	reader := login(tenant, "reader")
	queryURL := dataServer.URL + "/data/query"
	rootField, midField := root.Definition.Schema.Properties[0].ID, mid.Definition.Schema.Properties[0].ID
	var directory c.QueryContext
	reader.request("GET", dataServer.URL+"/data/query/context?categoryId="+category.ID+"&limit=50", nil, nil, 200, &directory)
	if len(directory.Models) != 2 {
		t.Fatal("business discovery did not restrict models")
	}
	for _, entry := range directory.Models {
		if entry.SchemaID == ungranted.Definition.ID || len(entry.Fields) != 1 {
			t.Fatal("business discovery disclosed ungranted model or fields")
		}
	}
	plain := c.QuerySpec{From: c.Source{SchemaID: root.Definition.ID}, Select: []string{rootField}, Page: c.Page{Limit: 1}}
	var page c.QueryResult
	reader.request("POST", queryURL, plain, map[string]string{"X-Tenant-ID": foreign, "X-User-ID": "admin"}, 200, &page)
	if len(page.Data) != 1 || !page.HasMore || page.NextCursor == "" || page.Data[0].ID != "1" || string(page.Data[0].Values[rootField]) != `"甲"` {
		t.Fatal("mapped row/tenant filter or pagination failed")
	}
	oldCursor := page.NextCursor
	for _, current := range []c.CurrentDefinition{root, mid} {
		for _, badField := range []string{current.Definition.Schema.Properties[2].ID, rootField + "invalid"} {
			bad := c.QuerySpec{From: c.Source{SchemaID: current.Definition.ID}, Select: []string{badField}, Page: c.Page{Limit: 10}}
			if badField == current.Definition.Schema.Properties[2].ID {
				reader.request("POST", queryURL, bad, nil, 403, nil)
			} else {
				reader.request("POST", queryURL, bad, nil, 422, nil)
			}
		}
		reader.request("GET", dataServer.URL+"/data/schemas/"+current.Definition.ID+"/instances/"+map[bool]string{true: "3", false: "12"}[current.Definition.ID == root.Definition.ID], nil, nil, 404, nil)
	}
	for _, crossField := range []struct{ schemaID, fieldID string }{{root.Definition.ID, midField}, {mid.Definition.ID, rootField}} {
		reader.request("POST", queryURL, c.QuerySpec{From: c.Source{SchemaID: crossField.schemaID}, Select: []string{crossField.fieldID}, Page: c.Page{Limit: 10}}, nil, 422, nil)
	}
	reader.request("POST", queryURL, c.QuerySpec{From: c.Source{SchemaID: ungranted.Definition.ID}, Select: []string{ungranted.Definition.Schema.Properties[0].ID}, Page: c.Page{Limit: 10}}, nil, 403, nil)
	outsider.request("POST", queryURL, plain, nil, 404, nil)
	rows := c.QuerySpec{From: c.Source{SchemaID: root.Definition.ID}, Select: []string{"n0." + rootField, "n1." + midField, "n2." + rootField}, Rows: &c.RowQuery{Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: root.Definition.ID, Alias: "root"}, {ID: "n1", SchemaID: mid.Definition.ID, Alias: "middle"}, {ID: "n2", SchemaID: root.Definition.ID, Alias: "leaf"}}, Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: forward.Definition.ID, Direction: "out"}, {From: "n1", To: "n2", LinkID: back.Definition.ID, Direction: "out"}}}, Page: c.Page{Limit: 1}}
	var joined c.QueryResult
	paths := map[string]bool{}
	checkPath := func(row c.QueryRow) {
		if len(row.Entities) != 3 || row.Entities[0].InstanceID != "1" {
			t.Fatal("hidden root entered multi-source path")
		}
		key := row.Entities[1].InstanceID + "/" + row.Entities[2].InstanceID
		if key != "11/2" && key != "13/1" || paths[key] {
			t.Fatal("hidden intermediate or duplicate path disclosed")
		}
		if string(row.Values["n0."+rootField]) != `"甲"` || string(row.Values["n1."+midField]) != map[string]string{"11": `"中间甲"`, "13": `"中间乙"`}[row.Entities[1].InstanceID] {
			t.Fatal("same-ID foreign tenant value entered multi-source path")
		}
		paths[key] = true
	}
	reader.request("POST", queryURL, rows, nil, 200, &joined)
	if len(joined.Rows) != 1 || len(joined.Rows[0].Entities) != 3 || !joined.HasMore || joined.NextCursor == "" {
		t.Fatal("authorized two-hop source path missing")
	}
	checkPath(joined.Rows[0])
	rowCursor := joined.NextCursor
	rows.Page.Cursor = rowCursor
	reader.request("POST", queryURL, rows, nil, 200, &joined)
	if len(joined.Rows) != 1 || joined.HasMore {
		t.Fatal("hidden intermediate row affected complete paths")
	}
	checkPath(joined.Rows[0])
	rows.Page.Cursor = ""
	badRows := rows
	badRows.Select = []string{"n1." + mid.Definition.Schema.Properties[2].ID}
	reader.request("POST", queryURL, badRows, nil, 403, nil)
	for _, linkID := range []string{forward.Definition.ID, back.Definition.ID} {
		withoutLink := slices.DeleteFunc(append([]c.PermissionRule(nil), rules...), func(rule c.PermissionRule) bool { return rule.RoleID == role.ID && rule.ResourceID == linkID })
		savePolicy(withoutLink)
		rows.Page.Cursor = rowCursor
		reader.request("POST", queryURL, rows, nil, 403, nil)
		rows.Page.Cursor = ""
		savePolicy(rules)
	}
	plain.Page.Cursor = oldCursor
	reader.request("POST", queryURL, plain, nil, 422, nil)
	plain.Page.Cursor = ""
	reader.request("POST", queryURL, rows, nil, 200, &joined)
	outsider.request("GET", dataServer.URL+"/data/sources/"+mySource.ID, nil, nil, 404, nil)
	reader.request("GET", dataServer.URL+"/data/sources/"+pgSource.ID, nil, nil, 403, nil)
	previousOPA := accounts.OPA.URL
	accounts.OPA.URL = "http://127.0.0.1:1"
	reader.request("POST", queryURL, plain, nil, 503, nil)
	reader.request("POST", queryURL, rows, nil, 503, nil)
	accounts.OPA.URL = previousOPA
	reader.request("POST", queryURL, plain, nil, 200, &page)
	for _, source := range []struct {
		proxy *permissionSourceProxy
		query c.QuerySpec
	}{{myProxy, plain}, {pgProxy, c.QuerySpec{From: c.Source{SchemaID: mid.Definition.ID}, Select: []string{midField}, Page: c.Page{Limit: 10}}}} {
		source.proxy.disconnect(true)
		for _, query := range []c.QuerySpec{source.query, rows} {
			var failure map[string]any
			_, status := reader.requestStatus("POST", queryURL, query, nil, &failure, 422)
			if failure["data"] != nil || failure["rows"] != nil || status != 422 || failure["code"] != "source_connection_failed" {
				t.Fatal("unavailable source returned partial business data")
			}
		}
		source.proxy.disconnect(false)
		reader.request("POST", queryURL, source.query, nil, 200, &page)
	}
	for _, spec := range []struct {
		db    *sql.DB
		table string
		query c.QuerySpec
	}{{my, myTable, plain}, {pg, pgTable, c.QuerySpec{From: c.Source{SchemaID: mid.Definition.ID}, Select: []string{midField}, Page: c.Page{Limit: 10}}}} {
		execSQL(spec.db, "ALTER TABLE "+spec.table+" RENAME COLUMN label TO label_unavailable")
		for _, query := range []c.QuerySpec{spec.query, rows} {
			var failure map[string]any
			_, status := reader.requestStatus("POST", queryURL, query, nil, &failure, 422, 409)
			if failure["data"] != nil || failure["rows"] != nil || status < 400 {
				t.Fatal("drift returned partial data")
			}
		}
		execSQL(spec.db, "ALTER TABLE "+spec.table+" RENAME COLUMN label_unavailable TO label")
		reader.request("POST", queryURL, spec.query, nil, 200, &page)
	}
	contextField := c.NewID()
	contextModel := publish(c.Definition{Kind: c.KindSchema, Name: "私有判权资料", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: contextField, Name: "允许区域", DataType: "string", Required: true}}}})
	var contextRow c.Instance
	contextPath := dataServer.URL + "/data/schemas/" + contextModel.Definition.ID + "/instances"
	admin.request("POST", contextPath, c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{contextField: raw("allowed")}}, nil, 201, &contextRow)
	contextReader := &platform.RemoteObjectContext{URL: dataServer.URL, ServiceToken: serviceToken, Client: dataServer.Client()}
	accounts.ObjectContext = contextReader.Read
	dynamicRules := append([]c.PermissionRule(nil), rules...)
	for index := range dynamicRules {
		if dynamicRules[index].RoleID == role.ID && dynamicRules[index].ResourceID == root.Definition.ID && dynamicRules[index].Operation == "instance.query" {
			dynamicRules[index].RowFilter = &c.Expression{Op: "eq", Field: root.Definition.Schema.Properties[1].ID, ValueRef: &c.PermissionValueRef{Source: "object", SchemaID: contextModel.Definition.ID, FieldID: contextField, InstanceID: contextRow.ID}}
		}
	}
	savePolicy(dynamicRules)
	reader.request("POST", queryURL, plain, nil, 200, &page)
	reader.request("GET", contextPath+"/"+contextRow.ID, nil, nil, 403, nil)
	unavailableContext := &platform.RemoteObjectContext{URL: "http://127.0.0.1:1", ServiceToken: serviceToken}
	accounts.ObjectContext = unavailableContext.Read
	reader.request("POST", queryURL, plain, nil, 403, nil)
	accounts.ObjectContext = contextReader.Read
	admin.request("DELETE", contextPath+"/"+contextRow.ID, nil, map[string]string{"If-Match": strconv.Quote(contextRow.ETag)}, 204, nil)
	reader.request("POST", queryURL, plain, nil, 403, nil)
	savePolicy(rules)
	for _, ref := range []c.PermissionValueRef{{Source: "object", SchemaID: mid.Definition.ID, FieldID: midField, InstanceID: "11"}, {Source: "link-path", SchemaID: mid.Definition.ID, FieldID: midField}} {
		var latest c.PolicyRecord
		admin.request("GET", meta.URL+"/metadata/admin/policy", nil, nil, 200, &latest)
		bad := append(append([]c.PermissionRule(nil), rules...), c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Operation: "instance.query", ResourceID: root.Definition.ID, Effect: "allow", ReadFields: []string{rootField}, RowFilter: &c.Expression{Op: "eq", Field: rootField, ValueRef: &ref}})
		admin.request("PUT", meta.URL+"/metadata/admin/policy", c.PermissionPolicy{Rules: bad}, map[string]string{"If-Match": strconv.Quote(latest.ETag)}, 422, nil)
		reader.request("POST", queryURL, plain, nil, 200, &page)
	}
	t.Log("real TLS/Cookie/OPA with MySQL/PostgreSQL: source/model/field/row/tenant restrictions, two-hop authorization, stale cursors, unavailable TCP sources, physical drift and unsupported dynamic source rejection passed")
	denyInvoke := append(append([]c.PermissionRule(nil), rules...), c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Operation: "function.invoke", ResourceID: fn.Definition.ID, Effect: "deny"})
	taskPath := execServer.URL + "/execution/invocations"
	startWorker := func() context.CancelFunc {
		workerCtx, stop := context.WithCancel(ctx)
		config := execConfig
		config.WorkerContext, config.ExternalWorkers = workerCtx, false
		_ = execution.NewHandler(config)
		t.Cleanup(stop)
		return stop
	}
	awaitEvidence := func(id, want string) {
		deadline := time.Now().Add(25 * time.Second)
		for time.Now().Before(deadline) {
			var status, rawRecord string
			if ee.DB().QueryRowContext(ctx, "SELECT status,record_json FROM af_execution_invocations WHERE tenant_id=? AND id=?", tenant, id).Scan(&status, &rawRecord) != nil {
				t.Fatal("task evidence unavailable")
			}
			if status == want {
				var record execution.Record
				if json.Unmarshal([]byte(rawRecord), &record) != nil || len(record.Invocation.Output) != 0 || record.Invocation.Error == nil || record.Invocation.Error.Code != "authorization_or_definition_changed" {
					t.Fatal("revoked task persisted private output")
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("task did not reach required protected terminal state")
	}
	var queuedTask c.Invocation
	request := c.InvocationRequest{DefinitionID: fn.Definition.ID, Async: true, Input: map[string]json.RawMessage{}}
	reader.request("POST", taskPath, request, map[string]string{"Idempotency-Key": c.NewID()}, 202, &queuedTask)
	beforeRevokedRun := runner.calls.Load()
	savePolicy(denyInvoke)
	stopQueued := startWorker()
	awaitEvidence(queuedTask.ID, "failed")
	if runner.calls.Load() != beforeRevokedRun {
		t.Fatal("queued revoked task reached the actual runner")
	}
	var failedStatus c.Invocation
	reader.request("GET", taskPath+"/"+queuedTask.ID, nil, nil, 200, &failedStatus)
	if failedStatus.Status != "failed" || len(failedStatus.Output) != 0 || failedStatus.Error == nil || failedStatus.Error.Code != "authorization_or_definition_changed" {
		t.Fatal("revoked task status disclosed protected output")
	}
	stopQueued()
	savePolicy(rules)
	for _, revokeSession := range []bool{false, true} {
		active := login(tenant, "reader")
		runner.completed, runner.release = make(chan struct{}), make(chan struct{})
		runner.gate.Store(true)
		var task c.Invocation
		active.request("POST", taskPath, request, map[string]string{"Idempotency-Key": c.NewID()}, 202, &task)
		stopDelivery := startWorker()
		select {
		case <-runner.completed:
		case <-time.After(20 * time.Second):
			var evidence string
			if ee.DB().QueryRowContext(ctx, "SELECT record_json FROM af_execution_invocations WHERE tenant_id=? AND id=?", tenant, task.ID).Scan(&evidence) != nil {
				t.Fatal("actual Python task did not reach delivery gate; protected evidence unavailable")
			}
			var record execution.Record
			if json.Unmarshal([]byte(evidence), &record) != nil {
				t.Fatal("actual Python task did not reach delivery gate; protected evidence invalid")
			}
			code := ""
			if record.Invocation.Error != nil {
				code = record.Invocation.Error.Code
			}
			t.Fatalf("actual Python task did not reach delivery gate: status=%s code=%s attempt=%d runner_calls=%d", record.Invocation.Status, code, record.Invocation.Attempt, runner.calls.Load())
		}
		if revokeSession {
			active.request("POST", meta.URL+"/metadata/auth/logout", nil, nil, 204, nil)
		} else {
			savePolicy(denyInvoke)
		}
		close(runner.release)
		awaitEvidence(task.ID, "failed")
		want := 200 // A valid owner session may read failure status, never the output.
		if revokeSession {
			want = 401
		}
		failedStatus = c.Invocation{}
		active.request("GET", taskPath+"/"+task.ID, nil, nil, want, &failedStatus)
		if !revokeSession && (failedStatus.Status != "failed" || len(failedStatus.Output) != 0 || failedStatus.Error == nil || failedStatus.Error.Code != "authorization_or_definition_changed") {
			t.Fatal("post-compute revoked task disclosed protected output")
		}
		stopDelivery()
		savePolicy(rules)
	}
	reader = login(tenant, "reader")
	key := c.NewID()
	var success c.Invocation
	reader.request("POST", taskPath, request, map[string]string{"Idempotency-Key": key}, 202, &success)
	stopSuccess := startWorker()
	success = waitForJobHTTP(t, reader, taskPath+"/"+success.ID)
	if success.Status != "succeeded" || string(success.Output[fn.Definition.Function.Output[0].ID]) != `"private-task-result"` {
		t.Fatal("authorized actual task failed")
	}
	savePolicy(denyInvoke)
	reader.request("GET", taskPath+"/"+success.ID, nil, nil, 403, nil)
	reader.request("POST", taskPath, request, map[string]string{"Idempotency-Key": key}, 403, nil)
	outsider.request("GET", taskPath+"/"+success.ID, nil, nil, 404, nil)
	stopSuccess()
	savePolicy(rules)
	reader.request("POST", meta.URL+"/metadata/auth/logout", nil, nil, 204, nil)
	reader.request("POST", queryURL, plain, nil, 401, nil)
	t.Log("actual Python background execution: queued revocation, post-compute policy/session revocation, no protected output persistence, successful-result and idempotent replay revocation passed")
}
