package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

// No CREATE DATABASE, DROP or cleanup of pre-existing data. After a run,
// including a partial migration, the next run needs fresh disposable schemas.
func openGraphStores(t *testing.T, ctx context.Context, dsns [4]string) [4]*storage.Engine {
	t.Helper()
	names, err := graphDatabaseNames(dsns)
	if err != nil {
		t.Fatal(err)
	}
	var engines [4]*storage.Engine
	for i, dsn := range dsns {
		engine, err := storage.Open(ctx, storage.Config{Driver: "mysql", DSN: dsn, MaxOpen: 8, MaxIdle: 2})
		if err != nil {
			t.Fatalf("could not open graph database %d", i+1)
		}
		t.Cleanup(func() { _ = engine.Close() })
		engines[i] = engine
		// Hold one connection per database until both sites have stopped.
		// Competing copies of this test must fail before either can share a store.
		conn, err := engine.DB().Conn(ctx)
		if err != nil {
			t.Fatal("graph database preflight connection failed")
		}
		t.Cleanup(func() { _ = conn.Close() })
		var locked int
		var selected string
		if conn.QueryRowContext(ctx, "SELECT DATABASE(), GET_LOCK(LOWER(DATABASE()), 0)").Scan(&selected, &locked) != nil ||
			selected != names[i] || locked != 1 {
			t.Fatalf("graph database %d is not the requested exclusive test schema", i+1)
		}
		var objects int
		const inventory = `SELECT
			(SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()) +
			(SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema=DATABASE()) +
			(SELECT COUNT(*) FROM information_schema.events WHERE event_schema=DATABASE())`
		if conn.QueryRowContext(ctx, inventory).Scan(&objects) != nil || objects != 0 {
			t.Fatalf("graph database %d must be empty and readable before migration", i+1)
		}
	}
	// All four inventories must pass before the first DDL statement.
	for i, engine := range engines {
		service, migrations := "data", data.Migrations
		if i%2 == 0 {
			service = "metadata"
			migrations = append(append([]storage.Migration{}, metadata.Migrations...), identity.Migrations...)
		}
		if storage.Migrate(ctx, engine.DB(), service, migrations) != nil {
			t.Fatalf("explicit %s migration failed for graph database %d", service, i+1)
		}
	}
	return engines
}

func startGraphSite(t *testing.T, ctx context.Context, me, de *storage.Engine, opa string) graphSite {
	t.Helper()
	tenant, password := "graph-"+c.NewID(), "Graph!"+c.NewID()
	token := c.NewID() + c.NewID()
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	accounts := identity.NewStore(me.DB(), &platform.OPAAuthorizer{URL: opa,
		Client: &http.Client{Timeout: 5 * time.Second, CheckRedirect: noRedirect}}, publicSecurityOrigin)
	if accounts.Bootstrap(ctx, tenant, "admin", password) != nil {
		t.Fatal("bootstrap isolated graph account")
	}
	mux := http.NewServeMux()
	meta := httptest.NewTLSServer(platform.ProtectSessionRoutes(token, true, accounts, mux))
	t.Cleanup(meta.Close)
	checker := &platform.RemoteSessionChecker{URL: meta.URL, ServiceToken: token, Client: meta.Client()}
	authorizer := &platform.RemoteAuthorizer{URL: meta.URL, ServiceToken: token, Client: meta.Client()}
	app := data.NewHandler(data.Config{Engine: de, Authorizer: authorizer, SessionChecker: checker,
		MetadataURL: meta.URL, ServiceToken: token, CursorSecret: c.NewID() + c.NewID(), HTTPClient: meta.Client()})
	records := httptest.NewTLSServer(platform.ProtectSessionRoutes(token, false, checker, app))
	t.Cleanup(records.Close)
	mux.Handle("/metadata/auth/", accounts.NewHandler())
	mux.Handle("POST /internal/identity/session", executionInternal(token, func(w http.ResponseWriter, r *http.Request) {
		var input c.SessionCheck
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			platform.WriteError(w, 400, "invalid_json", "无效请求")
			return
		}
		session, err := accounts.CheckSession(r.Context(), input)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, session)
	}))
	mux.Handle("POST /internal/authorization/decision", executionInternal(token, func(w http.ResponseWriter, r *http.Request) {
		var input c.AuthorizationCheck
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			platform.WriteError(w, 400, "invalid_json", "无效请求")
			return
		}
		decision, err := accounts.Authorize(r.Context(), input.Principal, input.Request)
		if err != nil {
			identity.WriteError(w, err)
			return
		}
		platform.WriteJSON(w, 200, decision)
	}))
	mux.Handle("/", metadata.NewHandler(metadata.Config{Engine: me, Authorizer: accounts, SessionChecker: accounts,
		CallablePolicyReferences: accounts, DataURL: records.URL, ServiceToken: token, HTTPClient: records.Client()}))
	gateway := startPythonCLIGateway(t, accounts, meta, records)
	cert := savePythonCLICertificate(t, t.TempDir(), gateway)
	admin := &publicSecurityHTTP{t: t, client: &http.Client{Transport: meta.Client().Transport,
		Timeout: 30 * time.Second, CheckRedirect: noRedirect}}
	var session c.Session
	headers := admin.request("POST", meta.URL+"/metadata/auth/login",
		c.LoginRequest{Tenant: tenant, Username: "admin", Password: password}, nil, 200, &session)
	response := http.Response{Header: headers}
	admin.cookies, admin.csrf = response.Cookies(), session.CSRFToken
	if len(admin.cookies) != 1 || admin.csrf == "" || session.User.TenantID != tenant || session.User.ID == "" {
		t.Fatal("graph login did not establish the requested tenant session")
	}
	return graphSite{admin, meta, records, tenant, password, gateway.URL, cert}
}

func TestOntologyIndependentGraphTransfer(t *testing.T) {
	dsns := [4]string{os.Getenv("ONTOLOGY_TEST_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_DATA_DSN"),
		os.Getenv("ONTOLOGY_TEST_TARGET_METADATA_DSN"), os.Getenv("ONTOLOGY_TEST_TARGET_DATA_DSN")}
	if dsns[2] == "" && dsns[3] == "" {
		t.Skip("set both ONTOLOGY_TEST_TARGET_*_DSN variables for independent ontology graph transfer")
	}
	opa, python := os.Getenv("ONTOLOGY_TEST_OPA_URL"), os.Getenv("ONTOLOGY_TEST_IMPORT_PYTHON")
	if validateBackupOPA(opa) != nil || python == "" {
		t.Fatal("independent graph transfer requires a loopback OPA and ONTOLOGY_TEST_IMPORT_PYTHON with RDFLib")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	stores := openGraphStores(t, ctx, dsns)
	source := startGraphSite(t, ctx, stores[0], stores[1], opa)
	target := startGraphSite(t, ctx, stores[2], stores[3], opa)
	if source.tenant == target.tenant || source.origin == target.origin || source.admin.csrf == target.admin.csrf ||
		source.admin.cookies[0].Value == target.admin.cookies[0].Value {
		t.Fatal("expected independent graph sites and sessions")
	}
	// Each site must resolve only sessions issued by its own identity store.
	source.admin.request("GET", target.meta.URL+"/metadata/auth/session", nil, nil, 401, nil)
	target.admin.request("GET", source.meta.URL+"/metadata/auth/session", nil, nil, 401, nil)
	publish := func(d c.Definition) c.CurrentDefinition {
		var draft, current c.CurrentDefinition
		path := source.meta.URL + "/metadata/definitions"
		headers := source.admin.request("POST", path, d, nil, 201, &draft)
		path += "/" + draft.Definition.ID
		source.admin.request("POST", path+"/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, nil)
		source.admin.request("GET", path, nil, nil, 200, &current)
		return current
	}
	verifyGraphTransfer(t, ctx, source, target, publish, python, c.User{})
}
