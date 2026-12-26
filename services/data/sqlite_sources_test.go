package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func makeSQLiteSample(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "本地 #1.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE demo(id INTEGER, note TEXT); INSERT INTO demo VALUES(9007199254740993,NULL)")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSQLiteRegistry(t *testing.T) {
	path := makeSQLiteSample(t)
	a := sqliteSource{Tenant: "tenant", ID: "demo", Name: "本地", Path: path}
	b := a
	b.Tenant = "other"
	raw, _ := json.Marshal([]sqliteSource{a, b})
	for _, bad := range []string{"null", "{}", "[] {}", string(raw), `[{"path":"relative.db","tenantId":"t","name":"local","id":"x"}]`} {
		if _, err := ParseSQLiteSources(bad); err == nil || strings.Contains(err.Error(), path) {
			t.Fatal("unsafe registry accepted or exposed")
		}
	}
}

func TestSQLiteSourceHTTP(t *testing.T) {
	path := makeSQLiteSample(t)
	raw, _ := json.Marshal([]sqliteSource{{Tenant: "tenant", ID: "demo", Name: "本地", Path: path}, {Tenant: "other", ID: "foreign", Name: "hidden", Path: makeSQLiteSample(t)}})
	reg, err := ParseSQLiteSources(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	calls, revoke := 0, false
	checker := sourceSessionCheckerFunc(func(context.Context, c.SessionCheck) (c.Session, error) {
		calls++
		return c.Session{User: c.User{TenantID: "tenant", ID: "actor", Enabled: true, Administrator: !revoke || calls < 2}, ExpiresAt: time.Now().Add(time.Minute).Unix()}, nil
	})
	h := NewHandler(Config{SQLiteSources: reg, SessionChecker: checker})
	request := func(admin bool, suffix string, status int) string {
		t.Helper()
		calls = 0
		r := sourceRequest("GET", "/data/sqlite-sources"+suffix, admin)
		r.AddCookie(&http.Cookie{Name: platform.SessionCookieName, Value: strings.Repeat("s", 48)})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(body, "hidden") || strings.Contains(body, ".db") || (status != 200 && strings.Contains(body, "9007199254740993")) {
			t.Fatalf("unexpected status or exposure: %d %s", w.Code, body)
		}
		return body
	}
	request(false, "", 403)
	if !strings.Contains(request(true, "", 200), "本地") {
		t.Fatal("missing source")
	}
	request(true, "/foreign/tables", 404)
	if !strings.Contains(request(true, "/demo/tables", 200), "demo") {
		t.Fatal("missing table")
	}
	const preview = "/demo/preview?table=demo"
	request(true, preview+"&table=demo", 400)
	if !strings.Contains(request(true, preview, 200), `["9007199254740993",null]`) {
		t.Fatal("lost int64 precision or NULL")
	}
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Exec("UPDATE demo SET note='updated'"); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(request(true, preview, 200), "updated") {
		t.Fatal("preview did not read the latest committed value")
	}
	revoke = true
	request(true, preview, 403)
	revoke = false
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	request(true, preview, 503)
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("missing file recreated")
	}
	if err = os.Rename(makeSQLiteSample(t), path); err != nil {
		t.Fatal(err)
	}
	request(true, preview, 503)
}
