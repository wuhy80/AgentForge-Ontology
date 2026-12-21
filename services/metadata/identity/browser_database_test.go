package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage/postgresql"
	"github.com/wuhy80/AgentForge-Ontology/services/metadata/identity"
)

func TestPostgreSQLBrowserSessions(t *testing.T) {
	testBrowserSessions(t, "postgresql", "IDENTITY_POSTGRES_TEST_DSN")
}

func TestMySQLBrowserSessions(t *testing.T) {
	testBrowserSessions(t, "mysql", "IDENTITY_BROWSER_MYSQL_TEST_DSN")
}

// The integration script owns migration and teardown of the isolated databases.
func testBrowserSessions(t *testing.T, driver, dsnEnv string) {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skipf("set %s for the migrated browser session test database", dsnEnv)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	registry := storage.NewRegistry()
	param := "?"
	if driver == "postgresql" {
		if postgresql.Register(registry) != nil {
			t.Fatal("register PostgreSQL adapter")
		}
		param = "$1"
	}
	engine, err := registry.Open(ctx, storage.Config{Driver: driver, DSN: dsn, MaxOpen: 4, MaxIdle: 2})
	if err != nil {
		t.Fatal("open browser session test database")
	}
	defer engine.Close()

	const origin = "https://identity.test"
	store := identity.NewDatabaseStore(engine, nil, origin)
	api := store.NewHandler()
	tenant, otherTenant := "browser-"+contracts.NewID(), "browser-"+contracts.NewID()
	original, replacement, changed, otherPassword := contracts.NewID(), contracts.NewID(), contracts.NewID(), contracts.NewID()
	bootstrap := func(tenant, username, password string) {
		t.Helper()
		if store.Bootstrap(ctx, tenant, username, password) != nil {
			t.Fatal("bootstrap administrator")
		}
	}
	bootstrap(tenant, "admin", original)
	bootstrap(otherTenant, "admin", otherPassword)

	type browser struct {
		cookie  *http.Cookie
		session contracts.Session
	}
	request := func(method, path string, b browser, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil && json.NewEncoder(&buf).Encode(body) != nil {
			t.Fatal("encode browser request")
		}
		r := httptest.NewRequestWithContext(ctx, method, origin+path, &buf)
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		if b.cookie != nil {
			r.AddCookie(b.cookie)
		}
		if b.session.CSRFToken != "" {
			r.Header.Set("X-CSRF-Token", b.session.CSRFToken)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: HTTP %d, want %d", method, path, w.Code, want)
		}
		return w
	}
	readSession := func(w *httptest.ResponseRecorder, tenant string) contracts.Session {
		t.Helper()
		var s contracts.Session
		if json.Unmarshal(w.Body.Bytes(), &s) != nil || s.User.TenantID != tenant ||
			s.User.ID == "" || s.User.Username != "admin" || !s.User.Administrator || !s.User.Enabled ||
			len(s.User.RoleIDs) != 1 || s.User.RoleIDs[0] == "" || len(s.CSRFToken) != 64 || s.ExpiresAt <= time.Now().Unix() {
			t.Fatal("invalid administrator session")
		}
		return s
	}
	issued := func(w *httptest.ResponseRecorder, tenant string) browser {
		t.Helper()
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != identity.SessionCookieName || cookies[0].Value == "" ||
			!cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].Path != "/" || cookies[0].SameSite != http.SameSiteStrictMode {
			t.Fatal("invalid browser session cookie")
		}
		return browser{cookie: cookies[0], session: readSession(w, tenant)}
	}
	login := func(tenant, password string) browser {
		t.Helper()
		input := contracts.LoginRequest{Tenant: tenant, Username: "ADMIN", Password: password}
		return issued(request("POST", "/metadata/auth/login", browser{}, input, 200), tenant)
	}
	checkSession := func(b browser) {
		t.Helper()
		s := readSession(request("GET", "/metadata/auth/session", b, nil, 200), b.session.User.TenantID)
		if s.User.ID != b.session.User.ID || s.User.RoleIDs[0] != b.session.User.RoleIDs[0] ||
			s.CSRFToken != b.session.CSRFToken || s.ExpiresAt != b.session.ExpiresAt {
			t.Fatal("session read did not preserve the issued identity and session")
		}
	}
	logout := func(b browser) {
		t.Helper()
		w := request("POST", "/metadata/auth/logout", b, nil, 204)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != identity.SessionCookieName || cookies[0].Value != "" || cookies[0].MaxAge >= 0 {
			t.Fatal("logout did not clear the session cookie")
		}
		request("GET", "/metadata/auth/session", b, nil, 401)
	}

	first := login(tenant, original)
	other := login(otherTenant, otherPassword)
	if driver == "postgresql" {
		request("GET", "/metadata/admin/users", first, nil, 404)
		request("GET", "/metadata/auth/connections", first, nil, 404)
		if _, err := store.CheckSession(ctx, contracts.SessionCheck{AccessToken: "unsupported", Method: "GET"}); err == nil {
			t.Fatal("unsupported external token accepted")
		}
		if decision, err := store.Authorize(ctx, contracts.Principal{TenantID: tenant, Subject: first.session.User.ID}, contracts.AuthorizationRequest{Operation: "definition.read"}); err == nil || decision.Allow {
			t.Fatal("unavailable business authorization was not rejected")
		}
	}
	if first.session.User.ID == other.session.User.ID || first.session.User.RoleIDs[0] == other.session.User.RoleIDs[0] {
		t.Fatal("administrators or roles shared across tenants")
	}
	bootstrap(tenant, "admin", replacement)
	bootstrap(tenant, "another-admin", replacement)
	checkSession(first)
	second := login(tenant, original)
	if first.session.User.ID != second.session.User.ID || first.session.User.RoleIDs[0] != second.session.User.RoleIDs[0] ||
		first.cookie.Value == second.cookie.Value {
		t.Fatal("repeated bootstrap changed the administrator or login reused a session")
	}
	rejectLogin := func(password string) {
		t.Helper()
		input := contracts.LoginRequest{Tenant: tenant, Username: "admin", Password: password}
		request("POST", "/metadata/auth/login", browser{}, input, 401)
	}
	rejectLogin(replacement)
	rejectLogin(otherPassword)

	// Neither a missing token nor a valid token from another session can log out this browser.
	invalid := first
	invalid.session.CSRFToken = ""
	request("POST", "/metadata/auth/logout", invalid, nil, 403)
	invalid.session.CSRFToken = second.session.CSRFToken
	request("POST", "/metadata/auth/logout", invalid, nil, 403)
	checkSession(first)
	checkSession(second)

	change := map[string]string{"currentPassword": original, "password": changed}
	fresh := issued(request("PUT", "/metadata/auth/password", first, change, 200), tenant)
	if fresh.session.User.ID != first.session.User.ID || fresh.cookie.Value == first.cookie.Value ||
		fresh.session.CSRFToken == first.session.CSRFToken {
		t.Fatal("password change did not rotate the administrator session")
	}
	request("GET", "/metadata/auth/session", first, nil, 401)
	request("GET", "/metadata/auth/session", second, nil, 401)
	checkSession(fresh)
	checkSession(other)
	logout(fresh)
	rejectLogin(original)
	again := login(tenant, changed)
	checkSession(again)
	logout(again)
	checkSession(other)
	logout(other)

	// Read only the two new tenants. Never log database errors or response bodies.
	checkAudit := func(admin contracts.User, want map[string]int) {
		t.Helper()
		var users int
		if engine.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM af_identity_users WHERE tenant_id="+param, admin.TenantID).Scan(&users) != nil || users != 1 {
			t.Fatal("expected exactly one bootstrapped account in the tenant")
		}
		rows, err := engine.DB().QueryContext(ctx, "SELECT actor_id,operation,target_id FROM af_identity_audit WHERE tenant_id="+param, admin.TenantID)
		if err != nil {
			t.Fatal("read tenant audit")
		}
		defer rows.Close()
		got := make(map[string]int)
		for rows.Next() {
			var actor, operation, target string
			if rows.Scan(&actor, &operation, &target) != nil || actor != admin.ID || target != admin.ID {
				t.Fatal("unexpected audit actor or target")
			}
			got[operation]++
		}
		if rows.Err() != nil || !maps.Equal(got, want) {
			t.Fatal("unexpected browser session audit events")
		}
	}
	checkAudit(first.session.User, map[string]int{"identity.bootstrap": 1, "auth.login": 3, "auth.password": 1, "auth.logout": 2})
	checkAudit(other.session.User, map[string]int{"identity.bootstrap": 1, "auth.login": 1, "auth.logout": 1})
}
