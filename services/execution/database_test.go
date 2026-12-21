package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/storage"
)

func testExecutionStore(t *testing.T, driver string) *SQLStore {
	t.Helper()
	key := "EXECUTION_TEST_DSN"
	if driver == "postgresql" {
		key = "EXECUTION_POSTGRES_TEST_DSN"
	}
	dsn := os.Getenv(key)
	if dsn == "" {
		t.Skip("set " + key + " to an isolated database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	engine, err := OpenDatabase(ctx, storage.Config{Driver: driver, DSN: dsn, MaxOpen: 8, MaxIdle: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { engine.Close() })
	if err := MigrateDatabase(ctx, engine); err != nil {
		t.Fatal(err)
	}
	store := NewSQLStore(engine)
	if err := store.CheckJobs(ctx); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestPostgreSQLExecutionProjection(t *testing.T) {
	store := testExecutionStore(t, "postgresql")
	tenant := "projection-" + c.NewID()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := store.DB.ExecContext(ctx, store.bind("DELETE FROM af_execution_invocations WHERE tenant_id=?"), tenant); err != nil {
			t.Errorf("clean up projection tenant: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const literal = `a\u0000b`
	input := map[string]json.RawMessage{
		"nul":     json.RawMessage(mustJSON("a\x00b")),
		"literal": json.RawMessage(mustJSON(literal)),
		"decimal": json.RawMessage(`9007199254740993123456789.1234567890123456789`),
		"huge":    json.RawMessage(`1e1000000`), // Valid JSON outside PostgreSQL numeric range.
	}
	action, function := c.NewID(), c.NewID()
	record := Record{
		TenantID: tenant, SubjectID: "caller", RequestKey: c.NewID(), RequestHash: digest(input),
		Input: input, DeadlineAt: time.Now().UTC().Add(-time.Minute),
		Root:           c.Definition{ID: action, Kind: c.KindAction, Action: &c.Callable{FunctionID: function, SideEffects: "none"}},
		Implementation: c.Definition{ID: function, Kind: c.KindFunction, Function: &c.Callable{SideEffects: "none"}},
		Invocation:     c.Invocation{ID: c.NewID(), DefinitionID: action, Kind: c.KindAction, Mode: c.InvocationModeDraft, Status: "running"},
	}
	if claimed, err := store.Claim(ctx, record); err != nil || !claimed {
		t.Fatalf("claim projection fixture: claimed=%v err=%v", claimed, err)
	}

	// Read the generated columns and the projected literal independently of the stored input.
	var target, implementation, projectedLiteral string
	var draftDeadline bool
	err := store.DB.QueryRowContext(ctx, store.bind(`SELECT pending_target, pending_implementation,
		draft_deadline = deadline_at, `+postgresqlRecordJSON001+` #>> '{input,literal}'
		FROM af_execution_invocations WHERE tenant_id=? AND id=?`), tenant, record.Invocation.ID).
		Scan(&target, &implementation, &draftDeadline, &projectedLiteral)
	if err != nil {
		t.Fatal(err)
	}
	if target != action || implementation != function || !draftDeadline || projectedLiteral != literal {
		t.Fatalf("unexpected projection: target=%q implementation=%q draftDeadline=%v literal=%q", target, implementation, draftDeadline, projectedLiteral)
	}

	checkInput := func(status string) {
		t.Helper()
		found, err := store.FindID(ctx, tenant, record.SubjectID, record.Invocation.ID)
		if err != nil {
			t.Fatal(err)
		}
		if found.Invocation.Status != status || len(found.Input) != len(input) {
			t.Fatalf("expected %s with original input, got %s with %d fields", status, found.Invocation.Status, len(found.Input))
		}
		for key, want := range input {
			if !bytes.Equal(found.Input[key], want) {
				t.Fatalf("%s: raw input %q changed", status, key)
			}
		}
		if status == "interrupted" && (found.Invocation.Error == nil || found.Invocation.Error.Code != "execution_interrupted" || found.Invocation.FinishedAt == "") {
			t.Fatal("expired draft lacks a terminal interruption")
		}
	}
	checkInput("running")
	if err := store.interruptExpiredInvocations(ctx); err != nil {
		t.Fatal(err)
	}
	checkInput("interrupted")
	for _, id := range []string{action, function} {
		if pending, err := store.hasUnfinishedDefinitionInvocation(ctx, tenant, id); err != nil || pending {
			t.Fatalf("interrupted draft still affects %s: pending=%v err=%v", id, pending, err)
		}
	}
}
