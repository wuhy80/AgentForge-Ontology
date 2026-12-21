package data

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedRecovery(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	h := &handler{cfg: Config{Engine: engine}}
	db := engine.DB()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	tenant, field := c.NewID(), c.NewID()
	d := c.Definition{Kind: c.KindSchema, ID: c.NewID(), TenantID: tenant, Name: "订单", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		Properties: []c.Property{{ID: field, Name: "订单号", DataType: "string"}},
		Indexes:    []c.Index{{ID: c.NewID(), Name: "订单号唯一", FieldIDs: []string{field}, Unique: true}},
	}}
	req := c.PrepareRequest{Definition: d, Digest: digest(d), OperationID: c.NewID()}
	spec, err := postgresManagedTable(d)
	if err != nil || len(spec.indexes) != 2 {
		t.Fatal("compile original schema")
	}
	table := "public." + pgManagedIdent(spec.name)
	conflict := "public." + pgManagedIdent(spec.indexes[1].name)
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+conflict+" (fixture integer)"); err != nil {
		t.Fatal("create isolated index conflict")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, "DROP TABLE IF EXISTS "+table); err != nil {
			t.Error("clean up recovery table")
		}
		if _, err := db.ExecContext(cleanup, "DROP TABLE IF EXISTS "+conflict); err != nil {
			t.Error("clean up conflict table")
		}
		if _, err := db.ExecContext(cleanup, "DELETE FROM af_data_gates WHERE tenant_id=$1", tenant); err != nil {
			t.Error("clean up recovery gate")
		}
	})
	var failure *apiError
	if _, err := h.postgresPublication(ctx, req, pgPrepare); !errors.As(err, &failure) || failure.status != 409 {
		t.Fatalf("expected index conflict, got %T", err)
	}
	var gone bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NULL AND to_regclass($2) IS NOT NULL
 AND NOT EXISTS (SELECT FROM af_data_gates WHERE tenant_id=$3)`, table, conflict, tenant).Scan(&gone); err != nil || !gone {
		t.Fatal("failed index creation left a gate or a table, or removed the conflict")
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE "+conflict); err != nil {
		t.Fatal("remove index conflict")
	}
	// Reuse the same operation ID. Exactly one caller should execute DDL.
	var wg sync.WaitGroup
	start := make(chan struct{})
	var results [4]c.PrepareResult
	var failures [4]error
	for i := range results {
		wg.Go(func() { <-start; results[i], failures[i] = h.postgresPublication(ctx, req, pgPrepare) })
	}
	close(start)
	wg.Wait()
	created := 0
	for i, res := range results {
		if failures[i] != nil || res.Status != "prepared" || res.OperationID != req.OperationID {
			t.Fatalf("retry failed: %T, state %s", failures[i], postgresErrorCode(failures[i]))
		}
		if len(res.Statements) > 0 {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("expected one DDL execution, got %d", created)
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM af_data_gates WHERE tenant_id=$1 AND status='prepared' AND operation_id=$2", tenant, req.OperationID).Scan(&n); err != nil || n != 1 {
		t.Fatal("retries did not retain one prepared gate")
	}
	// A second tenant cannot attach a new gate to an existing physical table.
	other := req
	other.Definition.TenantID = c.NewID()
	other.OperationID, other.Digest = c.NewID(), digest(other.Definition)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, "DELETE FROM af_data_gates WHERE tenant_id=$1", other.Definition.TenantID); err != nil {
			t.Error("clean up other tenant gate")
		}
	})
	if _, err := h.postgresPublication(ctx, other, pgPrepare); !errors.As(err, &failure) || failure.code != "unmanaged_table" {
		t.Fatal("gate admitted another tenant's table")
	}
}

// Compare generated edge plans to the actual PostgreSQL catalog. Each case
// uses a separate transaction and leaves neither endpoints nor edges behind.
func TestPostgreSQLManagedLinkTables(t *testing.T) {
	engine := isolatedPlatformTestEngine(t, "postgresql", "DATA_POSTGRES_MANAGED_TEST_DSN")
	for _, cardinality := range []string{"1:1", "1:N", "N:1", "N:M"} {
		for _, mode := range []string{"plain", "ordered", "temporal", "context"} {
			t.Run(cardinality+"/"+mode, func(t *testing.T) {
				ctx := t.Context()
				tx, err := engine.DB().BeginTx(ctx, nil)
				if err != nil {
					t.Fatal("open link table transaction")
				}
				defer tx.Rollback()
				create := func(d c.Definition) pgManagedTable {
					t.Helper()
					spec, err := postgresManagedTable(d)
					if err != nil {
						t.Fatalf("compile managed table: %T", err)
					}
					for _, stmt := range spec.statements() {
						if _, err := tx.ExecContext(ctx, stmt); err != nil {
							t.Fatalf("apply managed DDL: %T, state %s", err, postgresErrorCode(err))
						}
					}
					if err := verifyPostgresManagedTable(ctx, tx, spec); err != nil {
						t.Fatalf("verify managed table: %T", err)
					}
					return spec
				}
				a, b := pgDDLTestSchema(), pgDDLTestSchema()
				left, right := create(a), create(b)
				edge := pgDDLTestLink(cardinality)
				l := edge.Link
				l.SourceSchemaID, l.TargetSchemaID = a.ID, b.ID
				if mode != "plain" {
					l.Properties = []c.LinkProperty{{ID: c.NewID(), Name: "来源", DataType: "string"}}
				}
				switch mode {
				case "temporal":
					l.Temporal = true
				case "ordered":
					l.Ordered = true
				case "context":
					l.ContextSchemaID, l.TargetSchemaID, l.Topology = b.ID, a.ID, "dag"
				}
				create(edge)
				for _, endpoint := range []pgManagedTable{left, right} {
					if err := verifyPostgresManagedTable(ctx, tx, endpoint); err != nil {
						t.Fatalf("inbound foreign keys changed endpoint: %T", err)
					}
				}
				if err := tx.Rollback(); err != nil {
					t.Fatal("rollback link tables")
				}
			})
		}
	}
}
