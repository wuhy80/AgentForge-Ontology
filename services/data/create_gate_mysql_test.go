package data

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func singleCreateForTest(key, code string) mutationRequest {
	values := mutationValues(code)
	return mutationRequest{Operation: "create", ReceiptOp: "create", IdempotencyKey: key, Hash: digest(values),
		Commands: []mutationCommand{{Match: mutationMatch{ID: c.NewID()}, Values: values}}}
}

func checkCreateEffects(t *testing.T, f *mutationFixture, expected int) {
	t.Helper()
	if counts := f.counts(); counts != [3]int{expected, expected, 0} {
		t.Fatalf("objects, outbox, bulk receipts: %v", counts)
	}
	for _, table := range []string{"af_data_record_history", "af_data_idempotency"} {
		var count int
		if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=? AND schema_id=?", f.p.TenantID, f.current.Definition.ID).Scan(&count); err != nil || count != expected {
			t.Fatalf("%s count %d, want %d: %v", table, count, expected, err)
		}
	}
}

func TestMySQLMutationCreateAdmission(t *testing.T) {
	f := newMutationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	schema := f.current.Definition.ID
	decisions, err := f.core.mutationDecisions(ctx, f.p, schema, "create", "check")
	if err != nil {
		t.Fatal(err)
	}
	req := singleCreateForTest(c.NewID(), "NEW")
	// Hold the actual create at its final permission check, after writing
	// the object, history, outbox and receipt in the still-open transaction.
	orig := f.core.cfg.Authorizer
	checked := false
	f.core.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, a c.AuthorizationRequest) (c.Decision, error) {
		decision, err := orig.Authorize(ctx, p, a)
		if a.Operation != "instance.create" {
			return decision, err
		}
		checked = true
		const base = "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
		var status string
		probe, probeErr := f.engine.DB().BeginTx(ctx, nil)
		if probeErr != nil {
			return c.Decision{}, probeErr
		}
		defer probe.Rollback()
		var db *mysql.MySQLError
		if e := probe.QueryRowContext(ctx, base+" FOR UPDATE NOWAIT", p.TenantID, schema).Scan(&status); !errors.As(e, &db) || db.Number != 3572 {
			t.Errorf("publication not excluded: %v", e)
		}
		if e := probe.QueryRowContext(ctx, base+" FOR SHARE NOWAIT", p.TenantID, schema).Scan(&status); e != nil {
			t.Errorf("reader blocked by a new object: %v", e)
		} else {
			readCtx, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			got, e := f.core.executeQuery(readCtx, p, c.QuerySpec{From: c.Source{SchemaID: schema}, Select: []string{testFieldCode}, Page: c.Page{Limit: 10}})
			if e != nil || len(got.Data) != 0 {
				t.Errorf("reader could not read pre-commit snapshot: %v, rows=%d", e, len(got.Data))
			}
		}
		checkCreateEffects(t, f, 0)
		decision.Allow = false
		return decision, err
	})
	_, err = f.core.executeMutations(ctx, f.p, f.current, req, decisions)
	f.core.cfg.Authorizer = orig
	var api *apiError
	if !checked || !errors.As(err, &api) || api.status != 403 {
		t.Fatalf("revoked create: %v", err)
	}
	checkCreateEffects(t, f, 0)
	got, err := f.core.executeMutations(ctx, f.p, f.current, req, decisions)
	if err != nil || got.Replayed {
		t.Fatalf("rollback retained a claim: %v", err)
	}
	checkCreateEffects(t, f, 1)
}

func TestMySQLMutationCreateConcurrentReceipts(t *testing.T) {
	f := newMutationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	decisions, err := f.core.mutationDecisions(ctx, f.p, f.current.Definition.ID, "create", "check")
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result c.BulkWriteResult
		err    error
	}
	key := c.NewID()
	const n = 6
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]outcome, n)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			request := singleCreateForTest(key, "SAME")
			<-start
			results[i].result, results[i].err = f.core.executeMutations(ctx, f.p, f.current, request, decisions)
		}()
	}
	close(start)
	wg.Wait()
	first := 0
	var id, etag string
	for _, o := range results {
		if o.err != nil || len(o.result.Results) != 1 {
			t.Fatalf("concurrent request: %v", o.err)
		}
		row := o.result.Results[0]
		if id == "" {
			id, etag = row.ID, row.ETag
		}
		if id == "" || etag == "" || id != row.ID || etag != row.ETag {
			t.Fatal("same request returned different objects")
		}
		if !o.result.Replayed {
			first++
		}
	}
	if first != 1 {
		t.Fatalf("%d creates committed for one key", first)
	}
	var api *apiError
	if _, err := f.core.executeMutations(ctx, f.p, f.current, singleCreateForTest(key, "DIFFERENT"), decisions); !errors.As(err, &api) || api.code != "idempotency_conflict" {
		t.Fatalf("different intent accepted: %v", err)
	}
	checkCreateEffects(t, f, 1)
	// A business unique-key rejection must not leave a pending claim.
	second := c.NewID()
	if _, err := f.core.executeMutations(ctx, f.p, f.current, singleCreateForTest(second, "SAME"), decisions); err == nil {
		t.Fatal("duplicate business key accepted")
	}
	checkCreateEffects(t, f, 1)
	if result, err := f.core.executeMutations(ctx, f.p, f.current, singleCreateForTest(second, "OTHER"), decisions); err != nil || result.Replayed {
		t.Fatalf("retry after rollback: %v", err)
	}
	checkCreateEffects(t, f, 2)
}
