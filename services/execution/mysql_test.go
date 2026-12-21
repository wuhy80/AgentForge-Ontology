package execution

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLExecutionDurabilityIsolationAndConcurrentClaim(t *testing.T) {
	testExecutionDurabilityIsolationAndConcurrentClaim(t, "mysql")
}

func TestPostgreSQLExecutionDurabilityIsolationAndConcurrentClaim(t *testing.T) {
	testExecutionDurabilityIsolationAndConcurrentClaim(t, "postgresql")
}

func testExecutionDurabilityIsolationAndConcurrentClaim(t *testing.T, driver string) {
	t.Helper()
	store := testExecutionStore(t, driver)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tenant := "execution-test-" + c.NewID()
	defer func() {
		_, err := store.DB.ExecContext(context.Background(), store.bind("DELETE FROM af_execution_invocations WHERE tenant_id=?"), tenant)
		if err != nil {
			t.Error(err)
		}
	}()
	t.Run("SynchronousDeadline", func(t *testing.T) { verifySynchronousDeadline(t, ctx, store, tenant) })
	record := Record{TenantID: tenant, SubjectID: "caller", RequestKey: "same", RequestHash: digest("request"), ImageID: "sha256:test", Input: map[string]json.RawMessage{"输入": json.RawMessage(`"9223372036854775807"`)}, DeadlineAt: time.Now().UTC().Add(time.Minute), Invocation: c.Invocation{ID: c.NewID(), DefinitionID: "fn", Kind: c.KindFunction, Status: "running", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), CodeDigest: sourceDigest("code")}}
	record.Root = c.Definition{ID: "fn", Kind: c.KindFunction}
	record.Implementation = record.Root
	var claimed atomic.Int32
	var wg sync.WaitGroup
	failures := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := store.Claim(ctx, record)
			if err != nil {
				failures <- err
			}
			if ok {
				claimed.Add(1)
			}
		}()
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	if claimed.Load() != 1 {
		t.Fatalf("claimed=%d", claimed.Load())
	}
	t.Run("UnfinishedDefinitionImpact", func(t *testing.T) {
		action, function := c.NewID(), c.NewID()
		copy := record
		copy.RequestKey = "definition-impact"
		copy.Invocation.ID, copy.Invocation.DefinitionID, copy.Invocation.Kind = c.NewID(), action, c.KindAction
		copy.Root = c.Definition{ID: action, Kind: c.KindAction, Action: &c.Callable{FunctionID: function}}
		copy.Implementation = c.Definition{ID: function, Kind: c.KindFunction}
		copy.DeadlineAt = time.Now().UTC().Add(-time.Minute)
		if ok, err := store.Claim(ctx, copy); err != nil || !ok {
			t.Fatalf("seed Action invocation: claimed=%v err=%v", ok, err)
		}
		check := func(scope, id string, want bool) {
			t.Helper()
			got, err := store.hasUnfinishedDefinitionInvocation(ctx, scope, id)
			if err != nil || got != want {
				t.Fatalf("unfinished definition impact: got %v, want %v, err=%v", got, want, err)
			}
		}
		for _, state := range []string{"running", "committing", "queued", "job_running", "unknown_state", "succeeded"} {
			if _, err := store.DB.ExecContext(ctx, store.bind("UPDATE af_execution_invocations SET status=? WHERE tenant_id=? AND id=?"), state, tenant, copy.Invocation.ID); err != nil {
				t.Fatal(err)
			}
			check(tenant, action, state != "succeeded")
			check(tenant, function, state != "succeeded")
			check(tenant+"-foreign", function, false)
			check(tenant, c.NewID(), false)
		}
		token := strings.Repeat("t", 32)
		handler := NewHandler(Config{Store: store, ServiceToken: token})
		req := httptest.NewRequest("GET", "/internal/definitions/"+function+"/execution-impact", nil)
		req.Header.Set("X-Tenant-ID", tenant)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 401 {
			t.Fatalf("internal check without token returned %d", w.Code)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var impact map[string]bool
		if err := json.Unmarshal(w.Body.Bytes(), &impact); w.Code != 200 || err != nil ||
			!maps.Equal(impact, map[string]bool{"pending": false, "writeAdmissionFence": true, "draftAdmissionFence": true, "pendingReferencesChecked": true}) {
			t.Fatalf("unexpected authorized terminal impact response: %d %s", w.Code, w.Body.String())
		}
		setJSON := store.pick("JSON_SET(?,?,?)", "jsonb_set(?::jsonb, string_to_array(?, '.'), ?::jsonb)")
		updateDamaged := store.bind("UPDATE af_execution_invocations SET status='running', record_json=" + setJSON + " WHERE tenant_id=? AND id=?")
		for _, damaged := range []struct {
			path  string
			value any
			known string
		}{
			{"$.function.id", nil, action},
			{"$.function.id", 7, action},
			{"$.root.action.functionId", c.NewID(), action},
			{"$.invocation.definitionId", strings.Repeat("x", 129), function},
			{"$.root.id", c.NewID(), function},
		} {
			if store.postgres {
				damaged.path = strings.TrimPrefix(damaged.path, "$.")
				// jsonb_set needs a JSON value, including JSON null instead of SQL NULL.
				damaged.value = mustJSON(damaged.value)
			}
			if _, err := store.DB.ExecContext(ctx, updateDamaged, mustJSON(copy), damaged.path, damaged.value, tenant, copy.Invocation.ID); err != nil {
				t.Fatal(err)
			}
			check(tenant, damaged.known, true)
			check(tenant+"-foreign", function, false)
			if _, err := store.hasUnfinishedDefinitionInvocation(ctx, tenant, c.NewID()); err == nil {
				t.Fatal("unknown pending reference was treated as absent")
			}
		}
		for _, invalid := range []string{"", "*", "trailing ", "a/b", "a\\b", "a\x00b", strings.Repeat("界", 43)} {
			direct := copy
			direct.Invocation.DefinitionID = invalid
			direct.Root = c.Definition{ID: invalid, Kind: c.KindFunction}
			direct.Implementation = direct.Root
			if _, err := store.DB.ExecContext(ctx, store.bind("UPDATE af_execution_invocations SET record_json=? WHERE tenant_id=? AND id=?"), mustJSON(direct), tenant, copy.Invocation.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := store.hasUnfinishedDefinitionInvocation(ctx, tenant, c.NewID()); err == nil {
				t.Fatal("invalid reference in both snapshots was treated as absent")
			}
		}
		if _, err := store.DB.ExecContext(ctx, store.bind("UPDATE af_execution_invocations SET status='failed' WHERE tenant_id=? AND id=?"), tenant, copy.Invocation.ID); err != nil {
			t.Fatal(err)
		}
		check(tenant, c.NewID(), false)
	})
	// A second repository observes the durable operation, without process cache.
	reopened := &SQLStore{DB: store.DB, postgres: store.postgres}
	read, err := reopened.FindKey(ctx, tenant, "caller", "same")
	if err != nil || read.Invocation.ID != record.Invocation.ID || string(read.Input["输入"]) != `"9223372036854775807"` {
		t.Fatalf("read=%+v err=%v", read, err)
	}
	for _, scope := range [][2]string{{tenant, "other-user"}, {tenant + "-other", "caller"}} {
		if _, err := reopened.FindID(ctx, scope[0], scope[1], record.Invocation.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("foreign record exposed: %v", err)
		}
	}
	record.Invocation.Status = "succeeded"
	record.Invocation.Output = map[string]json.RawMessage{"result": json.RawMessage(`"9007199254740993.10"`)}
	record.Invocation.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if ok, err := store.Finish(ctx, record); err != nil || !ok {
		t.Fatalf("finish=%v %v", ok, err)
	}
	record.Invocation.Status = "failed"
	record.Invocation.Output = nil
	if ok, err := store.Finish(ctx, record); err != nil || ok {
		t.Fatalf("terminal record overwritten %v %v", ok, err)
	}
	read, err = reopened.FindID(ctx, tenant, "caller", record.Invocation.ID)
	if err != nil || read.Invocation.Status != "succeeded" || string(read.Invocation.Output["result"]) != `"9007199254740993.10"` {
		t.Fatalf("durable terminal record %+v %v", read, err)
	}
	// Persist a validated plan across repository restarts before Data can commit.
	record.RequestKey, record.Invocation.ID = "prepared", c.NewID()
	record.Invocation.Status, record.Invocation.Output = "running", nil
	if ok, err := store.Claim(ctx, record); err != nil || !ok {
		t.Fatalf("claim prepared %v %v", ok, err)
	}
	late := cloneRecord(record)
	record.Invocation.Status = "committing"
	record.Transaction = &c.WriteTransactionRequest{IdempotencyKey: "execution:" + record.Invocation.ID, Operations: []c.TransactionOperation{{SchemaID: "schema", Operation: "create", ClientKey: "a", Values: map[string]json.RawMessage{"field": json.RawMessage(`"value"`)}}}}
	record.PreparedOutput = map[string]json.RawMessage{"result": json.RawMessage(`"done"`)}
	if ok, err := store.Prepare(ctx, record); err != nil || !ok {
		t.Fatalf("prepare %v %v", ok, err)
	}
	late.Invocation.Status = "interrupted"
	if ok, err := store.Finish(ctx, late); err != nil || ok {
		t.Fatalf("late interruption overwrote committing %v %v", ok, err)
	}
	read, err = reopened.FindID(ctx, tenant, "caller", record.Invocation.ID)
	if err != nil || read.Invocation.Status != "committing" || read.Transaction == nil || len(read.PreparedOutput) != 1 {
		t.Fatal("prepared plan did not survive reopen")
	}
	read.Invocation.Status, read.Invocation.Output = "succeeded", read.PreparedOutput
	if ok, err := reopened.Finish(ctx, read); err != nil || !ok {
		t.Fatalf("finish prepared %v %v", ok, err)
	}
	if ok, err := store.Prepare(ctx, record); err != nil || ok {
		t.Fatalf("terminal record re-prepared %v %v", ok, err)
	}
}

func verifySynchronousDeadline(t *testing.T, ctx context.Context, store *SQLStore, tenant string) {
	now := time.Now().UTC()
	r := Record{TenantID: tenant, SubjectID: "draft-caller", RequestHash: digest("trial"), DeadlineAt: now.Add(-time.Hour),
		Root:       c.Definition{ID: "deadline-fn", Kind: c.KindFunction, Function: &c.Callable{SideEffects: "none"}},
		Invocation: c.Invocation{DefinitionID: "deadline-fn", Kind: c.KindFunction, Mode: c.InvocationModeDraft, Status: "running"}}
	r.Implementation = r.Root
	claim := func(candidate Record) Record {
		t.Helper()
		candidate.Invocation.ID, candidate.RequestKey = c.NewID(), c.NewID()
		if ok, err := store.Claim(ctx, candidate); err != nil || !ok {
			t.Fatalf("claim trial: %v %v", ok, err)
		}
		return candidate
	}
	excluded := []Record{}
	for _, modify := range []func(*Record){
		func(copy *Record) { copy.DeadlineAt = now.Add(time.Hour) },
		func(copy *Record) { copy.Invocation.Mode = "unknown" },
		func(copy *Record) {
			copy.Invocation.Mode = c.InvocationModeCurrent
			copy.DeadlineAt = now.Add(time.Hour)
		},
		func(copy *Record) { copy.Job = &jobAdmission{}; copy.Invocation.Status = "job_running" },
		func(copy *Record) {
			copy.Invocation.Status = "committing"
			copy.Transaction = &c.WriteTransactionRequest{}
		},
		func(copy *Record) { copy.Invocation.Status = "succeeded" },
		func(copy *Record) { copy.Root.Function = &c.Callable{SideEffects: "dataWrite"} },
	} {
		copy := r
		modify(&copy)
		excluded = append(excluded, claim(copy))
	}
	var oldest Record
	var expiredWrite Record
	for i := range 33 {
		r.DeadlineAt = now.Add(time.Duration(i-60) * time.Minute)
		switch i {
		case 1:
			r.Invocation.Mode = "" // Original records predate mode.
		case 2:
			r.Invocation.Mode = c.InvocationModeCurrent
		case 3:
			r.Root.Function = &c.Callable{SideEffects: "dataWrite", DataWrite: []c.DataWriteCapability{{SchemaID: "objects", Operations: []string{"create"}}}}
		}
		row := claim(r)
		if i == 0 {
			oldest = row
		}
		if i == 3 {
			expiredWrite = row
		}
	}
	// Prepare wins first on this row. Leave the expired deadline in place.
	prepared := claim(r)
	prepared.Invocation.Status = "committing"
	prepared.Transaction = &c.WriteTransactionRequest{IdempotencyKey: prepared.Invocation.ID}
	if ok, err := store.Prepare(ctx, prepared); err != nil || !ok {
		t.Fatalf("prepare before expiry sweep: %v %v", ok, err)
	}
	if err := store.interruptExpiredInvocations(ctx); err != nil {
		t.Fatal(err)
	}
	var interrupted int
	if err := store.DB.QueryRowContext(ctx, store.bind("SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND status='interrupted'"), tenant).Scan(&interrupted); err != nil || interrupted != 32 {
		t.Fatalf("interrupted records in one batch: %d, %v", interrupted, err)
	}
	lookup := func(row Record) Record {
		t.Helper()
		found, err := store.FindKey(ctx, tenant, row.SubjectID, row.RequestKey)
		if err != nil || found.Invocation.ID != row.Invocation.ID {
			t.Fatalf("lost original trial: %v", err)
		}
		return found
	}
	before := lookup(oldest)
	if before.Invocation.Status != "interrupted" || before.Invocation.Error == nil || before.Invocation.Error.Code != "execution_interrupted" ||
		before.Invocation.Output != nil || before.Invocation.FinishedAt == "" {
		t.Fatal("missing terminal interruption")
	}
	if ok, err := store.Claim(ctx, oldest); err != nil || ok {
		t.Fatalf("reclaimed interrupted trial: %v %v", ok, err)
	}
	oldest.Invocation.Status = "succeeded"
	if ok, err := store.Finish(ctx, oldest); err != nil || ok {
		t.Fatalf("late runner replaced interruption: %v %v", ok, err)
	}
	expiredWrite.Invocation.Status = "committing"
	expiredWrite.Transaction = &c.WriteTransactionRequest{IdempotencyKey: expiredWrite.Invocation.ID}
	if ok, err := store.Prepare(ctx, expiredWrite); err != nil || ok {
		t.Fatalf("late preparation replaced interruption: %v %v", ok, err)
	}
	if err := store.interruptExpiredInvocations(ctx); err != nil {
		t.Fatal(err)
	}
	if after := lookup(oldest); after.Invocation.FinishedAt != before.Invocation.FinishedAt || after.Invocation.Status != "interrupted" {
		t.Fatal("second sweep changed a terminal record")
	}
	if err := store.DB.QueryRowContext(ctx, store.bind("SELECT COUNT(*) FROM af_execution_invocations WHERE tenant_id=? AND status='interrupted'"), tenant).Scan(&interrupted); err != nil || interrupted != 33 {
		t.Fatalf("interrupted records after second batch: %d, %v", interrupted, err)
	}
	for _, row := range excluded {
		if found := lookup(row); found.Invocation.Status != row.Invocation.Status || found.Invocation.FinishedAt != "" {
			t.Fatalf("sweep changed ineligible record in state %s", row.Invocation.Status)
		}
	}
	if found := lookup(prepared); found.Invocation.Status != "committing" || found.Transaction == nil || found.Transaction.IdempotencyKey != prepared.Invocation.ID {
		t.Fatal("interruption discarded a prepared transaction")
	}
}
