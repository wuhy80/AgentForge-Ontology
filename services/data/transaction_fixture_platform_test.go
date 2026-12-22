package data

import (
	"context"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

const testRefID = "1b74bd75-135a-4f2f-8f10-7ac08918ef14"

func newManagedTransactionFixture(t *testing.T, driver string, configure func(*c.Link)) *managedRelationFixture {
	t.Helper()
	return managedFixture(t, driver, configure, func(d *c.Definition) {
		d.Schema.Properties = append(d.Schema.Properties, c.Property{ID: testRefID, Name: "引用标识", DataType: "uuid", Nullable: true})
		d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "唯一编码", Unique: true, FieldIDs: []string{testFieldCode}}}
	})
}

func (f *managedRelationFixture) cleanupTransactions(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, table := range []string{"af_data_outbox", "af_data_record_history", "af_data_transaction_receipts"} {
			if _, err := f.engine.DB().ExecContext(ctx, managedSQL("DELETE FROM "+table+" WHERE tenant_id=?", f.engine.Capabilities().Driver == "postgresql"), f.left.TenantID); err != nil {
				t.Errorf("clean up transaction fixture: %s", table)
			}
		}
	})
}

func (f *managedRelationFixture) transaction(t *testing.T, body c.WriteTransactionRequest, lookup bool, status int) c.WriteTransactionResult {
	t.Helper()
	path := "/data/transactions"
	if lookup {
		path += "/status"
	}
	var result c.WriteTransactionResult
	f.call(t, "POST", path, body, status, &result)
	return result
}

func (f *managedRelationFixture) txCounts(t *testing.T, left, right, edges, histories, events, receipts int) {
	t.Helper()
	for table, want := range map[string]int{quote(tableName(f.left.ID)): left, quote(tableName(f.right.ID)): right, quote(linkTableName(f.edge.ID)): edges, "af_data_record_history": histories, "af_data_outbox": events, "af_data_transaction_receipts": receipts} {
		if want < 0 {
			continue
		}
		stmt := managedSQL("SELECT COUNT(*) FROM "+table+" WHERE tenant_id=?", f.engine.Capabilities().Driver == "postgresql")
		var count int
		if err := f.engine.DB().QueryRowContext(t.Context(), stmt, f.left.TenantID).Scan(&count); err != nil || count != want {
			t.Fatalf("transaction counts got %d want %d (%T)", count, want, err)
		}
	}
}
