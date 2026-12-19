package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

type transactionSessionFunc func(context.Context, c.SessionCheck) (c.Session, error)

func (f transactionSessionFunc) CheckSession(ctx context.Context, check c.SessionCheck) (c.Session, error) {
	return f(ctx, check)
}

type transactionAuthorityFunc func(context.Context, c.Principal, c.AuthorizationRequest) (c.Decision, error)

func (f transactionAuthorityFunc) Authorize(ctx context.Context, p c.Principal, r c.AuthorizationRequest) (c.Decision, error) {
	return f(ctx, p, r)
}

func TestExecutionTransactionBridgeRequiresOriginalBrowserContext(t *testing.T) {
	key := strings.Repeat("k", 48)
	h := &handler{cfg: Config{ServiceToken: key}}
	for _, name := range []string{"service", "missing_session", "external", "safe_write", "wrong_key", "missing_origin"} {
		t.Run(name, func(t *testing.T) {
			body := c.ExecutionTransactionRequest{InvocationID: "invocation", Session: c.SessionCheck{Token: strings.Repeat("s", 64), Method: "POST", CSRFToken: strings.Repeat("c", 64), Origin: "https://workbench.test"}, Transaction: c.WriteTransactionRequest{IdempotencyKey: "execution:invocation"}}
			want := 403
			switch name {
			case "service":
				want = 401
			case "missing_session":
				body.Session.Token = ""
			case "external":
				body.Session.AccessToken = "mcp_" + strings.Repeat("a", 64)
			case "safe_write":
				body.Session.Method = "GET"
			case "wrong_key":
				body.Transaction.IdempotencyKey = "other"
			case "missing_origin":
				body.Session.Origin = ""
			}
			raw, _ := json.Marshal(body)
			request := httptest.NewRequest("POST", "/internal/execution/transactions", bytes.NewReader(raw))
			if name != "service" {
				request.Header.Set("Authorization", "Bearer "+key)
			}
			w := httptest.NewRecorder()
			h.executionTransactionHTTP(w, request)
			if w.Code != want {
				t.Fatalf("got %d want %d", w.Code, want)
			}
		})
	}
}

func TestExecutionTransactionPrincipalRechecksCSRFAndLiveSession(t *testing.T) {
	session := c.Session{User: c.User{ID: "user", TenantID: "tenant", Enabled: true}, CSRFToken: strings.Repeat("c", 64), ExpiresAt: time.Now().Add(time.Hour).Unix()}
	h := &handler{cfg: Config{SessionChecker: transactionSessionFunc(func(context.Context, c.SessionCheck) (c.Session, error) { return session, nil })}}
	check := c.SessionCheck{Token: strings.Repeat("s", 64), Method: "POST", CSRFToken: session.CSRFToken}
	if p, err := h.executionTransactionPrincipal(context.Background(), check); err != nil || p.TenantID != "tenant" || p.Subject != "user" {
		t.Fatal("live identity lost")
	}
	check.CSRFToken = ""
	if _, err := h.executionTransactionPrincipal(context.Background(), check); err == nil {
		t.Fatal("missing original CSRF accepted")
	}
	check.Method = "GET"
	if _, err := h.executionTransactionPrincipal(context.Background(), check); err != nil {
		t.Fatal("safe status lookup needs no CSRF")
	}
	session.User.Enabled = false
	if _, err := h.executionTransactionPrincipal(context.Background(), check); err == nil {
		t.Fatal("disabled identity accepted")
	}
}

func TestExecutionTransactionGuardBindsDefinitionsInvokeAndDeclaredWrites(t *testing.T) {
	fn := c.Definition{ID: "function", TenantID: "tenant", Kind: c.KindFunction, Function: &c.Callable{SideEffects: "dataWrite", DataWrite: []c.DataWriteCapability{{SchemaID: "schema", Operations: []string{"create"}}, {LinkID: "link", Operations: []string{"create"}}}, Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", Source: "def main(inputs,ctx): return {}", TimeoutSeconds: 5}}}
	action := c.Definition{ID: "action", TenantID: "tenant", Kind: c.KindAction, Action: &c.Callable{FunctionID: fn.ID, SideEffects: "dataWrite", DataWrite: fn.Function.DataWrite}}
	definitions := map[string]c.Definition{fn.ID: fn, action.ID: action}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d, ok := definitions[strings.TrimPrefix(r.URL.Path, "/metadata/definitions/")]
		if !ok {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)})
	}))
	defer server.Close()
	denied := ""
	h := &handler{cfg: Config{MetadataURL: server.URL, Authorizer: transactionAuthorityFunc(func(_ context.Context, _ c.Principal, r c.AuthorizationRequest) (c.Decision, error) {
		return c.Decision{Allow: r.Operation != denied, State: "state"}, nil
	})}, client: server.Client()}
	p := c.Principal{TenantID: "tenant", Subject: "user"}
	valid := c.ExecutionTransactionRequest{DefinitionID: action.ID, ImplementationID: fn.ID, DefinitionDigest: digest(action), ImplementationDigest: digest(fn), Transaction: c.WriteTransactionRequest{Operations: []c.TransactionOperation{{SchemaID: "schema", Operation: "create"}}, Links: []c.TransactionLinkCreate{{LinkID: "link", ClientKey: "edge"}}}}
	if err := h.checkExecutionTransaction(context.Background(), p, valid); err != nil {
		t.Fatal(err)
	}
	valid.Session = c.SessionCheck{Method: http.MethodGet, SessionFingerprint: strings.Repeat("a", 64)}
	if err := h.checkExecutionTransaction(context.Background(), p, valid); err != nil {
		t.Fatalf("async relation plan rejected: %v", err)
	}
	t.Run("browser job receipt", func(t *testing.T) {
		recovery := valid
		recovery.JobSessionFingerprint = valid.Session.SessionFingerprint
		recovery.Session = c.SessionCheck{Method: http.MethodGet, Token: strings.Repeat("s", 64)}
		owner := c.User{TenantID: p.TenantID, ID: p.Subject, Enabled: true}
		previous := h.cfg.SessionChecker
		t.Cleanup(func() { h.cfg.SessionChecker = previous })
		h.cfg.SessionChecker = transactionSessionFunc(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
			if check != (c.SessionCheck{Method: http.MethodGet, SessionFingerprint: recovery.JobSessionFingerprint}) {
				t.Fatal("expected the original job session check")
			}
			return c.Session{User: owner, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
		})
		if err := h.checkExecutionTransaction(t.Context(), p, recovery); err != nil {
			t.Fatal(err)
		}
		for _, user := range []c.User{
			{ID: p.Subject, TenantID: p.TenantID},
			{ID: "other", TenantID: p.TenantID, Enabled: true},
			{ID: p.Subject, TenantID: "other", Enabled: true},
		} {
			owner = user
			if err := h.checkExecutionTransaction(t.Context(), p, recovery); err == nil {
				t.Fatal("expected a live session for the same submitting identity")
			}
		}
	})
	for _, name := range []string{"root_invoke", "function_invoke", "snapshot", "scope", "undeclared_link", "undeclared_link_delete", "unbound"} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(valid)
			var body c.ExecutionTransactionRequest
			_ = json.Unmarshal(raw, &body)
			switch name {
			case "root_invoke":
				denied = "action.invoke"
			case "function_invoke":
				denied = "function.invoke"
			case "snapshot":
				body.ImplementationDigest = "old"
			case "scope":
				body.Transaction.Operations[0].Operation = "delete"
			case "undeclared_link":
				body.Transaction.Links[0].LinkID = "other"
			case "undeclared_link_delete":
				body.Transaction.LinkDeletes = []c.TransactionLinkDelete{{LinkID: "link"}}
			case "unbound":
				body.ImplementationID = action.ID
				body.ImplementationDigest = digest(action)
			}
			if err := h.checkExecutionTransaction(context.Background(), p, body); err == nil {
				t.Fatal("untrusted execution context accepted")
			}
			denied = ""
		})
	}
	const instance = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	action.Action.Runtime = fn.Function.Runtime
	action.Action.FunctionID = ""
	action.Action.Input = []c.Property{{ID: "anchor", Name: "对象", DataType: "uuid", Required: true}}
	action.Action.TargetSchemaIDs = []string{"schema"}
	action.Action.RecordRead = &c.ActionRecordRead{SchemaID: "schema", InstanceInputID: "anchor", FieldIDs: []string{"field"}}
	action.Action.DataWrite = []c.DataWriteCapability{{SchemaID: "schema", Operations: []string{"update"}}}
	definitions[action.ID] = action
	h.cfg.Authorizer = transactionAuthorityFunc(func(_ context.Context, _ c.Principal, r c.AuthorizationRequest) (c.Decision, error) {
		decision := c.Decision{Allow: true, State: "state"}
		if r.Operation == "instance.read" {
			decision.ReadFields = []string{"field"}
		}
		return decision, nil
	})
	body := c.ExecutionTransactionRequest{DefinitionID: action.ID, ImplementationID: action.ID,
		DefinitionDigest: digest(action), ImplementationDigest: digest(action), Session: c.SessionCheck{SessionFingerprint: strings.Repeat("a", 64)},
		RecordRead: &c.ExecutionRecordWriteGuard{InstanceID: instance, ETag: "original",
			Authorization: digest(c.Decision{Allow: true, State: "state", ReadFields: []string{"field"}})},
		Transaction: c.WriteTransactionRequest{Operations: []c.TransactionOperation{{SchemaID: "schema", Operation: "update", ID: instance, IfMatch: `"original"`}}},
	}
	if err := h.checkExecutionTransaction(context.Background(), p, body); err != nil {
		t.Fatalf("async guarded update rejected: %v", err)
	}
	action.Action.FunctionID, action.Action.Runtime = fn.ID, nil
	definitions[action.ID] = action
	body.ImplementationID, body.DefinitionDigest, body.ImplementationDigest = fn.ID, digest(action), digest(fn)
	if err := h.checkExecutionTransaction(context.Background(), p, body); err == nil {
		t.Fatal("guarded update accepted an implementation without a read declaration")
	}
	fn.Function.Input = []c.Property{{ID: "fn-input", Name: "对象", DataType: "uuid", Required: true}}
	fn.Function.RecordRead = &c.ActionRecordRead{SchemaID: "schema", InstanceInputID: "fn-input", FieldIDs: []string{"field"}}
	fn.Function.DataWrite = action.Action.DataWrite
	definitions[fn.ID] = fn
	body.ImplementationDigest = digest(fn)
	if err := h.checkExecutionTransaction(context.Background(), p, body); err != nil {
		t.Fatalf("matching bound update rejected: %v", err)
	}
	direct := body
	direct.Session.SessionFingerprint = ""
	direct.DefinitionID, direct.DefinitionDigest = fn.ID, digest(fn)
	if err := h.checkExecutionTransaction(context.Background(), p, direct); err == nil {
		t.Fatal("Function without an Action supplied its own record guard")
	}
	body.Transaction.Operations[0].IfMatch = `"replacement"`
	if err := h.checkExecutionTransaction(context.Background(), p, body); err == nil {
		t.Fatal("async guarded update accepted a substituted ETag")
	}
}

func TestMySQLExecutionTransactionGuardPasses(t *testing.T) {
	f := newTransactionFixture(t)
	model := f.current.Definition.ID
	fn := c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindFunction, Function: &c.Callable{
		SideEffects: "dataWrite", DataWrite: []c.DataWriteCapability{{SchemaID: model, Operations: []string{"create"}}},
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", Source: "def main(inputs,ctx): return {}", TimeoutSeconds: 5},
	}}
	direct := c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindAction, Action: fn.Function}
	bound := c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindAction, Action: &c.Callable{FunctionID: fn.ID, SideEffects: "dataWrite", DataWrite: fn.Function.DataWrite}}
	for _, d := range []c.Definition{fn, direct, bound} {
		f.defs[d.ID] = c.CurrentDefinition{Definition: d, Status: "active", ETag: digest(d)}
	}
	session := c.Session{User: c.User{ID: f.p.Subject, TenantID: f.p.TenantID, Enabled: true}, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	invoke := func(action, impl c.Definition, key, code string, lookup bool, deny string, pass int) (int, c.WriteTransactionResult) {
		t.Helper()
		calls := map[string]int{}
		body := c.ExecutionTransactionRequest{InvocationID: key, Session: c.SessionCheck{Method: "GET", SessionFingerprint: strings.Repeat("a", 64)},
			DefinitionID: action.ID, DefinitionDigest: digest(action), ImplementationID: impl.ID, ImplementationDigest: digest(impl),
			Transaction: c.WriteTransactionRequest{IdempotencyKey: "execution:" + key, Operations: []c.TransactionOperation{transactionCreate(model, "one", code)}}, Lookup: lookup}
		f.core.cfg.SessionChecker = transactionSessionFunc(func(_ context.Context, check c.SessionCheck) (c.Session, error) {
			if check != body.Session {
				t.Fatal("wrong session")
			}
			return session, nil
		})
		f.core.cfg.Authorizer = transactionAuthorityFunc(func(_ context.Context, _ c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			calls[req.Operation]++
			return c.Decision{Allow: req.Operation != deny || calls[req.Operation] != pass, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "state"}, nil
		})
		r := httptest.NewRequest("POST", "/internal/execution/transactions", bytes.NewReader(mustMutationJSON(t, body)))
		r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
		w := httptest.NewRecorder()
		f.core.executionTransactionHTTP(w, r)
		want := 2
		if pass == 1 {
			want = 1
		}
		if calls["action.invoke"] != want || (action.ID == impl.ID && calls["function.invoke"] != 0) || (action.ID != impl.ID && calls["function.invoke"] != want) {
			t.Fatalf("unexpected checks %v, status=%d", calls, w.Code)
		}
		if pass == 1 && calls["instance.create"] != 0 {
			t.Fatal("called object authorizer after invoke denial")
		}
		var result c.WriteTransactionResult
		if w.Code == 200 && json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal("invalid transaction response")
		}
		return w.Code, result
	}
	for _, pair := range []struct {
		action, impl c.Definition
		invoke, code string
	}{{direct, direct, "action.invoke", "DIRECT"}, {bound, fn, "function.invoke", "BOUND"}} {
		original := f.transactionCounts()
		if status, _ := invoke(pair.action, pair.impl, c.NewID(), pair.code, false, pair.invoke, 1); status != 403 || f.transactionCounts() != original {
			t.Fatal("invoke denial reached business transaction")
		}
		before := original
		before[3]++
		if status, r := invoke(pair.action, pair.impl, c.NewID(), pair.code, false, pair.invoke, 2); status != 200 || r.Committed || r.Status != "failed" || r.Error == nil || r.Error.Code != "forbidden" || f.transactionCounts() != before {
			t.Fatalf("precommit denial did not roll back: http=%d, status=%s, error=%v", status, r.Status, r.Error)
		}
		key := c.NewID()
		if status, r := invoke(pair.action, pair.impl, key, pair.code, false, "", 0); status != 200 || !r.Committed {
			t.Fatal("commit failed")
		}
		after := f.transactionCounts()
		if status, _ := invoke(pair.action, pair.impl, key, pair.code, true, pair.invoke, 2); status != 403 || f.transactionCounts() != after {
			t.Fatal("replay did not recheck authority")
		}
		if status, r := invoke(pair.action, pair.impl, key, pair.code, true, "", 0); status != 200 || !r.Committed || !r.Replayed || f.transactionCounts() != after {
			t.Fatal("replay modified transaction")
		}
	}
}
