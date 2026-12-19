package data

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// A second connection can test the exact locks held during final authorization
// without racing the query or inferring lock compatibility from latency.
func TestMySQLManagedReadGateCompatibility(t *testing.T) {
	f, link := newTransactionLinkSQLFixture(t, "1:N")
	receipt := f.transaction(mixedLinkRequest(f, link), false, 200)
	root, target, edge := f.current.Definition.ID, f.second.Definition.ID, link.Definition.ID
	keys := []string{root, target, edge}
	base := c.QuerySpec{From: c.Source{SchemaID: root}, Select: []string{testFieldCode}, Page: c.Page{Limit: 10}}
	agg, via, exists, rows := base, base, base, base
	agg.Select = nil
	agg.Aggregate = &c.AggregateQuery{Measures: []c.AggregateMeasure{{ID: "mCount", Op: "count"}}}
	via.From.SchemaID = target
	via.Via = &c.LinkTraversal{LinkID: edge, Direction: "out", InstanceID: receipt.LinkResults[0].Instance.SourceID}
	exists.Relation = &c.RelationFilter{LinkID: edge, Direction: "out", Operator: "exists"}
	rows.Rows = &c.RowQuery{Nodes: []c.RowQueryNode{{ID: "n0", SchemaID: root, Alias: "主表"}, {ID: "n1", SchemaID: target, Alias: "明细"}}, Joins: []c.RowQueryJoin{{From: "n0", To: "n1", LinkID: edge, Direction: "out"}}}
	rows.Select = []string{"n0." + testFieldCode, "n1." + testFieldCode}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const gateSQL = "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?"
	probe := func(id, lock string) error {
		tx, err := f.engine.DB().BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var status string
		return tx.QueryRowContext(ctx, gateSQL+lock+" NOWAIT", f.p.TenantID, id).Scan(&status)
	}
	blocked := func(err error) bool {
		var db *mysql.MySQLError
		return errors.As(err, &db) && db.Number == 3572
	}
	original := f.core.cfg.Authorizer
	for _, tc := range []struct {
		name string
		spec c.QuerySpec
		ids  []string
	}{
		{"projection", base, keys[:1]}, {"aggregate", agg, keys[:1]}, {"via", via, keys}, {"exists", exists, keys}, {"rows", rows, keys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() { f.core.cfg.Authorizer = original }()
			inspected := false
			f.core.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
				if !inspected && req.Operation == "instance.query" && blocked(probe(tc.ids[0], " FOR UPDATE")) {
					inspected = true
					for _, id := range tc.ids {
						if !blocked(probe(id, " FOR UPDATE")) {
							t.Error("writer could enter while read was in progress")
						}
						if err := probe(id, " FOR SHARE"); err != nil {
							t.Errorf("other reader blocked: %v", err)
						}
					}
				}
				return original.Authorize(ctx, p, req)
			})
			if _, err := f.core.executeQuery(ctx, f.p, tc.spec); err != nil || !inspected {
				t.Fatalf("query did not reach locked recheck: %v", err)
			}
			for _, id := range tc.ids {
				if err := probe(id, " FOR UPDATE"); err != nil {
					t.Fatalf("gate held after query: %v", err)
				}
			}
		})
	}
	t.Run("authorization changed during read", func(t *testing.T) {
		defer func() { f.core.cfg.Authorizer = original }()
		revoked := false
		f.core.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
			dec, err := original.Authorize(ctx, p, req)
			if req.Operation == "instance.query" && blocked(probe(root, " FOR UPDATE")) {
				revoked = true
				dec.Allow = false
			}
			return dec, err
		})
		result, err := f.core.executeQuery(ctx, f.p, base)
		var failure *apiError
		if !revoked || !errors.As(err, &failure) || failure.status != 403 || len(result.Data) != 0 {
			t.Fatalf("revoked result was not discarded: %v", err)
		}
		if err := probe(root, " FOR UPDATE"); err != nil {
			t.Fatalf("gate held after revoked result: %v", err)
		}
	})
	t.Run("stale digest", func(t *testing.T) {
		stale := f.current
		stale.ETag = "stale"
		err := f.engine.WithTx(ctx, func(tx *sql.Tx) error { return f.core.readGate(ctx, tx, f.p, stale) })
		var failure *apiError
		if !errors.As(err, &failure) || failure.status != 409 {
			t.Fatalf("stale mapping admitted: %v", err)
		}
	})
	t.Run("writer", func(t *testing.T) {
		if err := f.engine.WithTx(ctx, func(tx *sql.Tx) error {
			if err := f.core.gate(ctx, tx, f.p, f.current); err != nil {
				return err
			}
			if !blocked(probe(root, " FOR SHARE")) {
				t.Error("read entered exclusive write gate")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
