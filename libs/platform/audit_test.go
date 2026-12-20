package platform

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestCascadeDeleteAuditAndAccess(t *testing.T) {
	const base = "/data/schemas/PRIVATE_MODEL/instances/PRIVATE_ROOT/cascade-delete"
	for suffix, label := range map[string]string{
		"/preview":       "instance.cascade_delete_preview",
		"":               "instance.cascade_delete",
		"/status":        "instance.cascade_delete_status",
		"/batch/preview": "instance.cascade_delete_batch_preview",
		"/batch":         "instance.cascade_delete_batch",
		"/batch/status":  "instance.cascade_delete_batch_status",
	} {
		path := base + suffix
		if _, ok := AccessRoute(http.MethodPost, path); ok {
			t.Fatal("cascade endpoint exposed to external credentials")
		}
		var events []AuditEvent
		h := auditRequests("data", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"confirmation":"PRIVATE_RESPONSE"}`))
		}), func(e AuditEvent) { events = append(events, e) })
		body := `{"idempotencyKey":"PRIVATE_KEY","confirmation":"PRIVATE_CONFIRMATION"}`
		if strings.HasSuffix(suffix, "/preview") {
			body = "{}"
		}
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("If-Match", `"PRIVATE_ETAG"`)
		r.Header.Set("Cookie", "ontology_session=PRIVATE_SESSION")
		r.Header.Set("X-CSRF-Token", "PRIVATE_CSRF")
		h.ServeHTTP(httptest.NewRecorder(), r)
		raw, err := json.Marshal(events)
		if err != nil || len(events) != 1 || events[0].Operation != label || events[0].Status != 200 || strings.Contains(string(raw), "PRIVATE_") {
			t.Fatalf("missing or unsafe audit event for %s", label)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if _, ok := AccessRoute(method, path); ok || strings.HasPrefix(auditOperation(method, path), "instance.cascade_delete") {
				t.Fatalf("%s incorrectly exposed or classified as %s", method, label)
			}
		}
		for _, other := range []string{path + "/", path + "/extra", "/ontoapp-ontology" + path} {
			if strings.HasPrefix(auditOperation(http.MethodPost, other), "instance.cascade_delete") {
				t.Fatal("audit classified a different route as cascade")
			}
		}
	}
	if auditOperation(http.MethodDelete, "/data/schemas/model/instances/record") != "instance.delete" {
		t.Fatal("ordinary delete label changed")
	}
}

func TestPrivacyAuditUsesOnlyAuthoritativeIdentity(t *testing.T) {
	const secret = "DO_NOT_LOG_SYNTHETIC_SECRET"
	for _, authenticated := range []bool{false, true} {
		var events []AuditEvent
		app := auditRequests("data", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if authenticated {
				AuditIdentity(r, c.User{ID: "verified-user", TenantID: "verified-tenant"})
			}
			w.WriteHeader(403)
			_, _ = w.Write([]byte(secret))
		}), func(event AuditEvent) { events = append(events, event) })
		r := httptest.NewRequest("POST", "https://review.test/data/query?private="+secret, strings.NewReader(secret))
		for _, key := range []string{"Authorization", "Cookie", "X-CSRF-Token", "X-Tenant-ID", "X-User-ID", "X-Request-ID"} {
			r.Header.Set(key, secret)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if len(events) != 1 {
			t.Fatal("audit event missing")
		}
		event := events[0]
		raw, _ := json.Marshal(event)
		if strings.Contains(string(raw), secret) || event.Status != 403 || event.Operation != "instance.query" || !auditRequestID.MatchString(event.RequestID) || w.Header().Get("X-Request-ID") != event.RequestID {
			t.Fatal("unsafe audit event")
		}
		if authenticated && (event.Subject != "verified-user" || event.TenantID != "verified-tenant") || !authenticated && (event.Subject != "" || event.TenantID != "") {
			t.Fatal("untrusted audit subject")
		}
	}
}
