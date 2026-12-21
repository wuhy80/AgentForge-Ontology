package integration_test

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
	"github.com/wuhy80/AgentForge-Ontology/services/execution"
)

type lostTransactionResponse struct {
	inner execution.DataTransactionClient
	lost  bool
}

type asyncCommitLoss struct {
	execution.DataTransactionClient
	committed chan struct{}
	attempts  atomic.Int32
}

func (l *asyncCommitLoss) Execute(ctx context.Context, request c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
	result, err := l.DataTransactionClient.Execute(ctx, request)
	if err == nil && result.Committed && l.attempts.Add(1) == 1 {
		close(l.committed)
		return c.WriteTransactionResult{}, errors.New("lost async commit receipt")
	}
	return result, err
}

func verifyAsyncWriteRecoveryHTTP(t *testing.T, admin, submitter *executionHTTP, cfg execution.Config, db *sql.DB, roots *x509.CertPool, metaURL, dataURL string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "后台动作对象", Schema: &c.Schema{
		Mode: "schema_2_db", Properties: []c.Property{{Name: "代码", DataType: "string", Required: true}},
	}}).Definition
	field := schema.Schema.Properties[0].ID
	action := publish(c.Definition{Kind: c.KindAction, Name: "后台写入动作", Action: &c.Callable{
		SideEffects: "dataWrite", DataWrite: []c.DataWriteCapability{{SchemaID: schema.ID, Operations: []string{"create"}}},
		Input:  []c.Property{{Name: "代码", DataType: "string", Required: true}},
		Output: []c.Property{{Name: "完成", DataType: "boolean", Required: true}},
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 10,
			Source: fmt.Sprintf("def main(inputs, ctx):\n    ctx.data.create(%q, {%q:inputs['代码']}, 'record')\n    return {'完成': True}\n", schema.ID, field)},
	}}).Definition
	window, stop := context.WithTimeout(context.Background(), 45*time.Second)
	defer stop()
	dataClient := cfg.DataTransactions
	start := func(ctx context.Context, client execution.DataTransactionClient) *httptest.Server {
		cfg.WorkerContext, cfg.DataTransactions = ctx, client
		server := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, false, cfg.SessionChecker, execution.NewHandler(cfg)))
		roots.AddCert(server.Certificate())
		t.Cleanup(server.Close)
		return server
	}
	intent := c.InvocationRequest{DefinitionID: action.ID, Async: true, Input: map[string]json.RawMessage{action.Action.Input[0].ID: raw("worker")}}
	submitWithLostReceipt := func(caller *executionHTTP) (string, map[string]string, c.Invocation, *asyncCommitLoss) {
		loss := &asyncCommitLoss{DataTransactionClient: dataClient, committed: make(chan struct{})}
		workerContext, stopWorker := context.WithCancel(window)
		defer stopWorker()
		server := start(workerContext, loss)
		headers := map[string]string{"Idempotency-Key": c.NewID()}
		var job c.Invocation
		path := server.URL + "/execution/invocations"
		caller.request("POST", path, intent, headers, 202, &job)
		select {
		case <-loss.committed:
		case <-window.Done():
			t.Fatal("asynchronous write never reached its first commit")
		}
		return path, headers, job, loss
	}
	collection, headers, job, loss := submitWithLostReceipt(admin)
	path := "/execution/invocations/" + job.ID
	admin.request("DELETE", collection+"/"+job.ID, nil, nil, 409, nil)
	if _, err := db.ExecContext(window, executionFixtureSQL(db, "UPDATE af_execution_invocations SET deadline_at=UTC_TIMESTAMP(6) WHERE id=? AND status='committing'"), job.ID); err != nil {
		t.Fatal(err)
	}
	replacement, stopReplacement := context.WithCancel(window)
	defer stopReplacement()
	second := start(replacement, loss)
	for loss.attempts.Load() < 2 {
		select {
		case <-window.Done():
			t.Fatal("replacement worker never recovered the write")
		case <-time.After(50 * time.Millisecond):
		}
	}
	var finished c.Invocation
	admin.request("GET", second.URL+path, nil, nil, 200, &finished)
	if finished.Status != "succeeded" || finished.Transaction == nil || !finished.Transaction.Committed || finished.Attempt != 1 {
		t.Fatalf("unexpected recovered job: %+v", finished)
	}
	admin.request("POST", second.URL+"/execution/invocations", intent, headers, 200, &finished)
	if finished.ID != job.ID {
		t.Fatal("replay changed the invocation ID")
	}
	stopReplacement()
	// The owner may have two active browser sessions. Data checks the current
	// request and the submitting session when the browser recovers a job.
	intent.Input[action.Action.Input[0].ID] = raw("browser")
	collection, headers, job, _ = submitWithLostReceipt(submitter)
	var recovered c.Invocation
	admin.request("GET", collection+"/"+job.ID, nil, nil, 200, &recovered)
	if recovered.ID != job.ID || recovered.Attempt != 1 || string(recovered.Output[action.Action.Output[0].ID]) != "true" {
		t.Fatal("active submitting session did not authorize receipt recovery")
	}
	admin.request("POST", collection, intent, headers, 200, &recovered)
	intent.Input[action.Action.Input[0].ID] = raw("revoked")
	collection, headers, job, loss = submitWithLostReceipt(submitter)
	submitter.request("POST", metaURL+"/metadata/auth/logout", nil, nil, 204, nil)
	admin.request("GET", collection+"/"+job.ID, nil, nil, 401, nil)
	admin.request("POST", collection, intent, headers, 401, nil)
	if loss.attempts.Load() != 1 {
		t.Fatal("the revoked job was submitted to Data again")
	}
	var page c.QueryResult
	admin.request("POST", dataURL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema.ID}, Select: []string{field}, Page: c.Page{Limit: 10}}, nil, 200, &page)
	if len(page.Data) != 3 {
		t.Fatal("asynchronous recovery changed the logical write count")
	}
	expected := map[string]bool{`"worker"`: true, `"browser"`: true, `"revoked"`: true}
	for _, row := range page.Data {
		delete(expected, string(row.Values[field]))
	}
	if len(expected) != 0 {
		t.Fatal("jobs did not each leave exactly one committed row")
	}
}

func (l *lostTransactionResponse) Execute(ctx context.Context, request c.ExecutionTransactionRequest) (c.WriteTransactionResult, error) {
	result, err := l.inner.Execute(ctx, request)
	if err == nil && result.Committed && !request.Lookup && !l.lost {
		l.lost = true
		return c.WriteTransactionResult{}, errors.New("synthetic response loss after actual Data commit")
	}
	return result, err
}

func verifyTransactionRecoveryHTTP(t *testing.T, admin *executionHTTP, cfg execution.Config, roots *x509.CertPool, dataURL string,
	publish func(c.Definition) c.CurrentDefinition, savePolicy func([]c.PermissionRule), rules []c.PermissionRule, role string) {
	t.Helper()
	schema := publish(c.Definition{Kind: c.KindSchema, Name: "事务恢复对象", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{Name: "代码", DataType: "string", Required: true}, {Name: "主记录", DataType: "uuid", Nullable: true}}}}).Definition
	field := schema.Schema.Properties[0].ID
	parentField := schema.Schema.Properties[1].ID
	link := publish(c.Definition{Kind: c.KindLink, Name: "事务恢复关系", Link: &c.Link{
		SourceSchemaID: schema.ID, TargetSchemaID: schema.ID, ForwardName: "明细", ReverseName: "所属",
		Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
	}}).Definition
	source := fmt.Sprintf(`def main(inputs, ctx):
    ctx.data.create(%q, {%q: 'master'}, 'master')
    ctx.data.create(%q, {%q: 'child'}, 'child', value_refs={%q: {'clientKey': 'master'}})
    target = {'id': %q} if inputs['端点缺失'] else {'clientKey': 'child'}
    ctx.data.create_link(%q, {'clientKey': 'master'}, target, 'edge')
    return {'完成': True}
`, schema.ID, field, schema.ID, field, parentField, c.NewID(), link.ID)
	fn := publish(c.Definition{Kind: c.KindFunction, Name: "丢失响应事务恢复", Function: &c.Callable{
		SideEffects: "dataWrite", DataWrite: []c.DataWriteCapability{
			{SchemaID: schema.ID, Operations: []string{"create"}}, {LinkID: link.ID, Operations: []string{"create"}},
		},
		Input:   []c.Property{{Name: "端点缺失", DataType: "boolean", Required: true}},
		Output:  []c.Property{{Name: "完成", DataType: "boolean", Required: true}},
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 10, Source: source},
	}}).Definition
	loss := &lostTransactionResponse{inner: cfg.DataTransactions}
	cfg.DataTransactions = loss
	start := func() *httptest.Server {
		server := httptest.NewTLSServer(platform.ProtectSessionRoutes(serviceToken, false, cfg.SessionChecker, execution.NewHandler(cfg)))
		roots.AddCert(server.Certificate())
		return server
	}
	first := start()
	t.Cleanup(first.Close)
	intent := c.InvocationRequest{DefinitionID: fn.ID, Input: map[string]json.RawMessage{fn.Function.Input[0].ID: raw(true)}}
	var rolledBack c.Invocation
	admin.request("POST", first.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &rolledBack)
	if rolledBack.Status != "failed" || rolledBack.Transaction == nil || rolledBack.Transaction.Committed || rolledBack.Transaction.OperationCount != 3 {
		t.Fatal("missing relation endpoint did not roll back the mixed transaction")
	}
	query := c.QuerySpec{From: c.Source{SchemaID: schema.ID}, Select: []string{field, parentField}, Page: c.Page{Limit: 10}}
	var page c.QueryResult
	admin.request("POST", dataURL+"/data/query", query, nil, 200, &page)
	if len(page.Data) != 0 {
		t.Fatal("failed relation left objects behind")
	}
	intent.Input[fn.Function.Input[0].ID] = raw(false)
	key := c.NewID()
	var pending c.Invocation
	admin.request("POST", first.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": key}, 202, &pending)
	first.Close()
	if pending.Status != "committing" || len(pending.Output) != 0 || !loss.lost {
		t.Fatal("actual commit response loss not preserved")
	}
	// New handler, same SQL store, no in-memory invocation state survives.
	second := start()
	defer second.Close()
	savePolicy(append(append([]c.PermissionRule{}, rules...), c.PermissionRule{ID: c.NewID(), RoleID: role, Effect: "deny", Operation: "link.create", ResourceID: link.ID}))
	path := second.URL + "/execution/invocations/" + pending.ID
	var unconfirmed c.Invocation
	admin.request("GET", path, nil, nil, 202, &unconfirmed)
	if unconfirmed.Status != "committing" || unconfirmed.ID != pending.ID || len(unconfirmed.Output) != 0 {
		t.Fatal("lost relation authority delivered the committed result")
	}
	var denied c.Invocation
	admin.request("POST", second.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": c.NewID()}, 201, &denied)
	if denied.Status != "failed" || denied.Transaction == nil || denied.Transaction.Committed || len(denied.Output) != 0 {
		t.Fatal("object permissions allowed a denied relationship write")
	}
	savePolicy(rules)
	var result c.Invocation
	admin.request("GET", path, nil, nil, 200, &result)
	if result.Status != "succeeded" || result.Transaction == nil || !result.Transaction.Committed || result.Transaction.OperationCount != 3 ||
		result.ID != pending.ID || string(result.Output[fn.Function.Output[0].ID]) != "true" {
		t.Fatal("durable transaction did not recover after restart")
	}
	var replay c.Invocation
	admin.request("POST", second.URL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": key}, 200, &replay)
	if replay.ID != result.ID || replay.Status != result.Status || string(replay.Output[fn.Function.Output[0].ID]) != "true" {
		t.Fatal("same-key replay did not deliver the original confirmed result")
	}
	admin.request("POST", dataURL+"/data/query", query, nil, 200, &page)
	if len(page.Data) != 2 {
		t.Fatal("recovery duplicated a committed write")
	}
	var masterID, childID, referencedID string
	for _, row := range page.Data {
		if string(row.Values[field]) == `"master"` {
			masterID = row.ID
		} else if string(row.Values[field]) == `"child"` {
			childID = row.ID
			_ = json.Unmarshal(row.Values[parentField], &referencedID)
		}
	}
	if masterID == "" || referencedID != masterID {
		t.Fatal("recovery changed the SDK result ID reference")
	}
	var edges struct{ Data []c.LinkInstance }
	admin.request("GET", dataURL+"/data/links/"+link.ID+"/instances?direction=out&limit=2&instanceId="+masterID, nil, nil, 200, &edges)
	if len(edges.Data) != 1 || edges.Data[0].TargetID != childID {
		t.Fatal("mixed transaction recovery changed the committed relationship")
	}
}

// Runs within the isolated three-service, real OPA/session/container fixture.
// Verification uses public reads; no private database access supplies authority.
func verifyDataWriteTransactionsHTTP(t *testing.T, admin, other *executionHTTP, execURL, dataURL string, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	schemas := []c.CurrentDefinition{}
	for _, name := range []string{"事务来源甲", "事务来源乙"} {
		field := c.NewID()
		schemas = append(schemas, publish(c.Definition{Kind: c.KindSchema, Name: name, Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single", Properties: []c.Property{{ID: field, Name: "代码", DataType: "string", Required: true}, {Name: "主记录", DataType: "uuid", Nullable: true}}, Indexes: []c.Index{{ID: c.NewID(), Name: "代码唯一", Unique: true, FieldIDs: []string{field}}}}}))
	}
	sort.Slice(schemas, func(i, j int) bool { return schemas[i].Definition.ID < schemas[j].Definition.ID })
	a, b := schemas[0].Definition, schemas[1].Definition
	af, bf := a.Schema.Properties[0].ID, b.Schema.Properties[0].ID
	parentField := b.Schema.Properties[1].ID
	values := func(field, code string) map[string]json.RawMessage {
		return map[string]json.RawMessage{field: raw(code)}
	}
	var seed c.Instance
	admin.request("POST", dataURL+"/data/schemas/"+b.ID+"/instances", c.WriteRequest{Values: values(bf, "collision"), IdempotencyKey: c.NewID()}, nil, 201, &seed)
	rows := func(schema c.Definition, field, code string) []c.Instance {
		var page c.QueryResult
		admin.request("POST", dataURL+"/data/query", c.QuerySpec{From: c.Source{SchemaID: schema.ID}, Select: []string{field, schema.Schema.Properties[1].ID}, Where: &c.Expression{Op: "eq", Field: field, Value: raw(code)}, Page: c.Page{Limit: 10}}, nil, 200, &page)
		return page.Data
	}
	count := func(schema c.Definition, field, code string) int { return len(rows(schema, field, code)) }
	// Public mixed transaction and status share the same receipt and rights.
	direct := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{{SchemaID: a.ID, Operation: "create", ClientKey: "a", Values: values(af, "direct")}, {SchemaID: b.ID, Operation: "create", ClientKey: "b", Values: values(bf, "direct")}}}
	var transaction c.WriteTransactionResult
	admin.request("POST", dataURL+"/data/transactions", direct, nil, 200, &transaction)
	if !transaction.Committed || len(transaction.Results) != 2 {
		t.Fatal("public transaction did not commit")
	}
	admin.request("POST", dataURL+"/data/transactions/status", direct, nil, 200, &transaction)
	if !transaction.Replayed || !transaction.Committed {
		t.Fatal("public transaction receipt not recovered")
	}
	admin.request("POST", dataURL+"/data/transactions", direct, map[string]string{"X-CSRF-Token": ""}, 403, nil)
	other.request("POST", dataURL+"/data/transactions", direct, nil, 200, &transaction)
	if transaction.Committed || transaction.Status != "failed" || transaction.Error == nil || transaction.Error.Code != "not_found" {
		t.Fatal("foreign schema transaction was not denied")
	}
	if count(a, af, "direct") != 1 || count(b, bf, "direct") != 1 {
		t.Fatal("public transaction duplicated writes")
	}

	link := publish(c.Definition{Kind: c.KindLink, Name: "执行事务托管关系", Link: &c.Link{
		SourceSchemaID: a.ID, TargetSchemaID: b.ID, ForwardName: "执行明细", ReverseName: "执行主记录",
		Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"},
	}}).Definition

	for _, language := range []string{"python", "javascript", "go"} {
		entry, source := "main", ""
		switch language {
		case "python":
			source = fmt.Sprintf("def main(inputs, ctx):\n    ctx.data.create(%q, {%q: inputs['代码']}, 'a')\n    ctx.data.create(%q, {%q: 'collision' if inputs['碰撞'] else inputs['代码']}, 'b', value_refs={%q: {'clientKey': 'a'}})\n    ctx.data.create_link(%q, {'clientKey':'a'}, {'clientKey':'b'}, 'edge')\n    return {'完成': True}\n", a.ID, af, b.ID, bf, parentField, link.ID)
		case "javascript":
			source = fmt.Sprintf("function main(inputs, ctx) { ctx.data.create(%q, {[%q]: inputs['代码']}, 'a'); ctx.data.create(%q, {[%q]: inputs['碰撞'] ? 'collision' : inputs['代码']}, 'b', {[%q]: {clientKey:'a'}}); ctx.data.create_link(%q,{clientKey:'a'},{clientKey:'b'},'edge'); return {完成: true}; }", a.ID, af, b.ID, bf, parentField, link.ID)
		case "go":
			entry = "Main"
			source = fmt.Sprintf("package main\nfunc Main(inputs map[string]any, ctx *OntologyContext) map[string]any { ctx.Data.Create(%q,map[string]any{%q:inputs[\"代码\"]},\"a\");code:=inputs[\"代码\"];if inputs[\"碰撞\"]==true{code=\"collision\"};ctx.Data.Create(%q,map[string]any{%q:code},\"b\",map[string]OntologyResultReference{%q:{ClientKey:\"a\"}});ctx.Data.CreateLink(%q,OntologyLinkEndpoint{ClientKey:\"a\"},OntologyLinkEndpoint{ClientKey:\"b\"},\"edge\");return map[string]any{\"完成\":true} }", a.ID, af, b.ID, bf, parentField, link.ID)
		}
		newCallable := func() *c.Callable {
			return &c.Callable{SideEffects: "dataWrite", DataWrite: []c.DataWriteCapability{{SchemaID: a.ID, Operations: []string{"create"}}, {SchemaID: b.ID, Operations: []string{"create"}}, {LinkID: link.ID, Operations: []string{"create"}}}, Input: []c.Property{{Name: "代码", DataType: "string", Required: true}, {Name: "碰撞", DataType: "boolean", Required: true}}, Output: []c.Property{{Name: "完成", DataType: "boolean", Required: true}}, Runtime: &c.ScriptRuntime{Language: language, Source: source, Entrypoint: entry, TimeoutSeconds: 30}}
		}
		fn := publish(c.Definition{Kind: c.KindFunction, Name: language + "事务函数", Function: newCallable()})
		inline := publish(c.Definition{Kind: c.KindAction, Name: language + "事务动作", Action: newCallable()})
		boundCall := newCallable()
		boundCall.Runtime = nil
		boundCall.FunctionID = fn.Definition.ID
		bound := publish(c.Definition{Kind: c.KindAction, Name: language + "事务绑定动作", Action: boundCall})
		for _, d := range []c.Definition{fn.Definition, inline.Definition, bound.Definition} {
			call := d.Function
			if d.Kind == c.KindAction {
				call = d.Action
			}
			for _, fail := range []bool{false, true} {
				code := language + "-" + d.ID + fmt.Sprint(fail)
				intent := c.InvocationRequest{DefinitionID: d.ID, Input: map[string]json.RawMessage{call.Input[0].ID: raw(code), call.Input[1].ID: raw(fail)}}
				key := c.NewID()
				var invocation c.Invocation
				admin.request("POST", execURL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": key}, 201, &invocation)
				if invocation.Transaction == nil || invocation.Transaction.OperationCount != 3 {
					t.Fatal("missing transaction evidence")
				}
				if fail {
					if invocation.Status != "failed" || invocation.Transaction.Committed || count(a, af, code) != 0 || count(b, bf, code) != 0 {
						t.Fatal("second schema failure left partial writes")
					}
				} else if invocation.Status != "succeeded" || !invocation.Transaction.Committed || count(a, af, code) != 1 || count(b, bf, code) != 1 {
					t.Fatal("callable transaction failed")
				}
				if !fail {
					master, detail := rows(a, af, code)[0], rows(b, bf, code)[0]
					if string(detail.Values[parentField]) != string(raw(master.ID)) {
						t.Fatal("SDK reference did not resolve to the actual created master ID")
					}
					var edges struct{ Data []c.LinkInstance }
					admin.request("GET", dataURL+"/data/links/"+link.ID+"/instances?direction=out&limit=2&instanceId="+master.ID, nil, nil, 200, &edges)
					if len(edges.Data) != 1 || edges.Data[0].TargetID != detail.ID {
						t.Fatal("SDK did not create the managed relation between transaction results")
					}
				}
				var replay c.Invocation
				admin.request("POST", execURL+"/execution/invocations", intent, map[string]string{"Idempotency-Key": key}, 200, &replay)
				if replay.ID != invocation.ID || replay.Status != invocation.Status {
					t.Fatal("callable transaction replay changed execution")
				}
				if !fail && count(a, af, code) != 1 {
					t.Fatal("callable replay repeated a write")
				}
			}
		}
	}
	master := rows(a, af, "direct")[0]
	detail := rows(b, bf, "direct")[0]
	var edge c.LinkInstance
	edgeURL := dataURL + "/data/links/" + link.ID + "/instances"
	headers := admin.request("POST", edgeURL, c.LinkWriteRequest{SourceID: master.ID, TargetID: detail.ID}, nil, 201, &edge)
	deleteFn := publish(c.Definition{Kind: c.KindFunction, Name: "执行事务删除关系", Function: &c.Callable{
		SideEffects: "dataWrite", DataWrite: []c.DataWriteCapability{{LinkID: link.ID, Operations: []string{"delete"}}},
		Runtime: &c.ScriptRuntime{Language: "python", Entrypoint: "main", TimeoutSeconds: 10,
			Source: fmt.Sprintf("def main(inputs,ctx):\n    ctx.data.delete_link(%q,%q,%q,'remove-edge')\n    return {}\n", link.ID, edge.ID, headers.Get("ETag"))},
	}})
	intent := c.InvocationRequest{DefinitionID: deleteFn.Definition.ID, Input: map[string]json.RawMessage{}}
	key := map[string]string{"Idempotency-Key": c.NewID()}
	var deleted c.Invocation
	admin.request("POST", execURL+"/execution/invocations", intent, key, 201, &deleted)
	if deleted.Status != "succeeded" || deleted.Transaction == nil || !deleted.Transaction.Committed {
		t.Fatalf("link-only execution failed: %+v", deleted.Error)
	}
	var edges struct{ Data []c.LinkInstance }
	admin.request("GET", edgeURL+"?direction=out&limit=2&instanceId="+master.ID, nil, nil, 200, &edges)
	if len(edges.Data) != 0 {
		t.Fatal("relation remains after execution delete")
	}
	var replay c.Invocation
	admin.request("POST", execURL+"/execution/invocations", intent, key, 200, &replay)
	if replay.ID != deleted.ID || replay.Status != "succeeded" {
		t.Fatal("link-only deletion did not recover its original receipt")
	}
}
