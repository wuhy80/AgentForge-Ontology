package data

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func pgInternalReadTable(t *testing.T) *managedReadFixture {
	t.Helper()
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	d := testDefinition()
	d.ID, d.TenantID = c.NewID(), c.NewID()
	d.Schema.Properties[1].Precision = 20
	d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "编码唯一", Unique: true, FieldIDs: []string{testFieldCode}}}
	createManagedReadTable(t, engine, d)
	return &managedReadFixture{engine: engine, d: d}
}

func configurePGInternalReads(t *testing.T, f *managedReadFixture, cfg Config, resolve func(*http.Request) c.Definition) map[string]string {
	t.Helper()
	cfg.Engine, cfg.ServiceToken = f.engine, c.NewID()
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("X-Tenant-ID") != f.d.TenantID || r.Header.Get("Authorization") != "Bearer "+cfg.ServiceToken {
			w.WriteHeader(403)
			return
		}
		d := resolve(r)
		if r.URL.Path != "/metadata/definitions/"+d.ID {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"})
	}))
	t.Cleanup(meta.Close)
	cfg.MetadataURL = meta.URL
	f.app = NewHandler(cfg)
	return map[string]string{"Authorization": "Bearer " + cfg.ServiceToken, "X-Tenant-ID": f.d.TenantID}
}

func TestPostgreSQLInternalObjectValue(t *testing.T) {
	f := pgInternalReadTable(t)
	d, db := f.d, f.engine.DB()
	const path = "/internal/authorization/object-value"
	const block = "UPDATE af_data_gates SET status='blocked' WHERE tenant_id=$1 AND definition_id=$2"
	var reads, blockAt atomic.Int32
	cfg := Config{Authorizer: authorizerFunc(func(context.Context, c.Principal, c.AuthorizationRequest) (c.Decision, error) {
		t.Error("object-value must not recurse into authorization")
		return c.Decision{}, nil
	})}
	headers := configurePGInternalReads(t, f, cfg, func(r *http.Request) c.Definition {
		// Change only the gate, between the row read and the final gate check.
		if reads.Add(1) == blockAt.Load() {
			if _, err := db.ExecContext(r.Context(), block, d.TenantID, d.ID); err != nil {
				t.Errorf("block object context gate: %T", err)
			}
		}
		return d
	})
	lookup := func(input c.ObjectContextRequest, want string) string {
		t.Helper()
		if want == "" {
			var failure c.Error
			f.request(t, "POST", path, input, headers, 403, &failure)
			if failure.Code != "permission_context_unavailable" {
				t.Fatalf("unexpected context rejection %q", failure.Code)
			}
			return ""
		}
		var result c.ObjectContextResult
		f.request(t, "POST", path, input, headers, 200, &result)
		if string(result.Value) != want || len(result.Digest) != 64 {
			t.Fatal("incorrect object value or dependency digest")
		}
		return result.Digest
	}

	const id = "00000000-0000-4000-8000-000000000001"
	f.insert(t, d.TenantID, id, map[string]any{testFieldCode: "A", testFieldDept: "D1", testFieldPrice: "9007199254740993.001"})
	f.insert(t, c.NewID(), id, map[string]any{testFieldCode: "A", testFieldDept: "D1", testFieldPrice: "1.000"})
	match := c.ObjectContextRequest{SchemaID: d.ID, FieldID: testFieldPrice, MatchFieldID: testFieldCode, MatchValue: raw("A")}
	lookup(match, `"9007199254740993.001"`)
	match.MatchValue = raw("A\x00")
	lookup(match, "")
	match.MatchValue = raw("invalid")
	f.insert(t, d.TenantID, c.NewID(), map[string]any{testFieldCode: "invalid", testFieldDept: "D2", testFieldPrice: "NaN"})
	lookup(match, "")

	// The caller holds an uncommitted gate update. Neither check may lock
	// that row or see the uncommitted status.
	fixed := c.ObjectContextRequest{SchemaID: d.ID, InstanceID: id, FieldID: testFieldDept}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(t.Context(), block, d.TenantID, d.ID); err != nil {
		t.Fatal(err)
	}
	before := lookup(fixed, `"D1"`)
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(t.Context(), "UPDATE "+pgManagedIdent(tableName(d.ID))+" SET etag=$1 WHERE tenant_id=$2 AND id=$3", c.NewID(), d.TenantID, id); err != nil {
		t.Fatal(err)
	}
	if lookup(fixed, `"D1"`) == before {
		t.Fatal("changed row ETag was missing from dependency digest")
	}

	set := c.ObjectContextRequest{SchemaID: d.ID, FieldID: testFieldPrice, MatchFieldID: testFieldDept, MatchValue: raw("D1"), Mode: "set"}
	const second = "00000000-0000-4000-8000-000000000002"
	f.insert(t, d.TenantID, second, map[string]any{testFieldCode: "B", testFieldDept: "D1", testFieldPrice: "2.000"})
	for i := 2; i < 100; i++ {
		f.insert(t, d.TenantID, c.NewID(), map[string]any{testFieldCode: c.NewID(), testFieldDept: "D1", testFieldPrice: "9007199254740993.001"})
	}
	lookup(set, `["9007199254740993.001","2.000"]`)
	set.Mode = "scalar"
	lookup(set, "")
	set.Mode = "set"
	f.insert(t, d.TenantID, c.NewID(), map[string]any{testFieldCode: "extra", testFieldDept: "D1", testFieldPrice: "9007199254740993.001"})
	lookup(set, "") // Count evidence rows before deduplication.

	blockAt.Store(reads.Load() + 2)
	lookup(fixed, "")
	if reads.Load() != blockAt.Load() {
		t.Fatal("object value was not rechecked before delivery")
	}
	lookup(fixed, "")
	if reads.Load() != blockAt.Load()+1 {
		t.Fatal("already blocked gate did not stop the read at admission")
	}
}

func TestPostgreSQLInternalCurrentRecord(t *testing.T) {
	f := pgInternalReadTable(t)
	d := f.d
	id, hidden, invalid := c.NewID(), c.NewID(), c.NewID()
	etag := f.insert(t, d.TenantID, id, map[string]any{testFieldCode: "A", testFieldDept: "D1", testFieldPrice: "9007199254740993.001"})
	f.insert(t, d.TenantID, hidden, map[string]any{testFieldCode: "B", testFieldDept: "D2", testFieldPrice: "1.000"})
	f.insert(t, c.NewID(), hidden, map[string]any{testFieldCode: "B", testFieldDept: "D1", testFieldPrice: "2.000"})
	f.insert(t, d.TenantID, invalid, map[string]any{testFieldCode: "C", testFieldDept: "D1", testFieldPrice: "NaN"})
	action := c.Definition{ID: c.NewID(), TenantID: d.TenantID, Kind: c.KindAction, Action: &c.Callable{
		SideEffects: "none", Runtime: &c.ScriptRuntime{Language: "python"}, TargetSchemaIDs: []string{d.ID},
		Input:      []c.Property{{ID: "anchor", Name: "记录", DataType: "uuid", Required: true}},
		RecordRead: &c.ActionRecordRead{SchemaID: d.ID, InstanceInputID: "anchor", FieldIDs: []string{testFieldPrice}},
	}}
	user := c.User{ID: c.NewID(), TenantID: d.TenantID, Enabled: true}
	session := c.SessionCheck{Token: digest(c.NewID()), Method: "POST", CSRFToken: digest(c.NewID())}
	checker := transactionSessionFunc(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
		if check.Token != session.Token {
			return c.Session{}, nil
		}
		return c.Session{User: user, CSRFToken: session.CSRFToken, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	})
	decision := c.Decision{Allow: true, State: "read-1", ReadFields: []string{testFieldCode, testFieldPrice},
		RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("D1")}}
	var reads, changeAt int
	auth := authorizerFunc(func(_ context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		if p.TenantID != d.TenantID || p.Subject != user.ID {
			return c.Decision{}, nil
		}
		switch {
		case req.Operation == "action.invoke" && req.ResourceID == action.ID:
			return c.Decision{Allow: true, State: "invoke"}, nil
		case req.Operation == "instance.read" && req.ResourceID == d.ID:
			reads++
			if reads == changeAt {
				decision.State = "read-2"
			}
			return decision, nil
		}
		return c.Decision{}, nil
	})
	headers := configurePGInternalReads(t, f, Config{Authorizer: auth, SessionChecker: checker}, func(r *http.Request) c.Definition {
		if r.URL.Path == "/metadata/definitions/"+action.ID {
			return action
		}
		return d
	})
	const path = "/internal/execution/current-record"
	input := c.ActionRecordReadRequest{ActionID: action.ID, DefinitionDigest: digest(action), InstanceID: id,
		TenantID: d.TenantID, SubjectID: user.ID, Session: session}
	var snapshot c.ActionRecordSnapshot
	response := f.request(t, "POST", path, input, headers, 200, &snapshot)
	if response.Get("Cache-Control") != "no-store" || snapshot.ETag != etag || snapshot.Authorization != digest(decision) ||
		len(snapshot.Values) != 1 || string(snapshot.Values[testFieldPrice]) != `"9007199254740993.001"` {
		t.Fatal("expected only the declared field, exact decimal, ETag and authorization digest")
	}
	reject := func(status int, code string) {
		t.Helper()
		var failure c.Error
		f.request(t, "POST", path, input, headers, status, &failure)
		if failure.Code != code {
			t.Fatalf("current record returned %q, want %q", failure.Code, code)
		}
	}
	input.InstanceID = invalid
	reject(422, "invalid_value")
	input.InstanceID = hidden
	reject(404, "not_found")
	input.InstanceID = id
	decision.ReadFields = []string{testFieldCode}
	reject(403, "record_fields_unavailable")
	decision.ReadFields = []string{testFieldPrice}
	changeAt = reads + 2
	reject(409, "authorization_changed")
	input.DefinitionDigest = digest(c.NewID())
	reject(409, "definition_changed")
}
