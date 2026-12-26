package data

import (
	"sync"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// Source DDL commits separately. Lose the platform progress update after the
// source has committed, then race two retries against the same operation.
func TestPostgreSQLMappedPublicationRecovery(t *testing.T) {
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f := newMappedWritePlatformFixture(t, "postgresql", driver, "dedicated", "")
			d := f.current.Definition
			req := c.PrepareRequest{Definition: d, Digest: f.current.ETag, OperationID: c.NewID()}
			db := f.cfg.Engine.DB()
			name := pgManagedIdent(physical("mapped_fail_", req.OperationID))
			const steps = "ALTER TABLE public.af_data_mapped_steps "
			if !uuidPattern.MatchString(req.OperationID) {
				t.Fatal("invalid fixture operation")
			}
			if _, err := db.ExecContext(f.ctx, steps+"ADD CONSTRAINT "+name+" CHECK (operation_id <> '"+req.OperationID+"' OR status <> 'prepared') NOT VALID"); err != nil {
				t.Fatal(err)
			}
			release := sync.OnceFunc(func() {
				if _, err := db.Exec(steps + "DROP CONSTRAINT IF EXISTS " + name); err != nil {
					t.Error(err)
				}
			})
			t.Cleanup(release)
			const path = "/internal/publications/"
			f.requireStatus(f.request("POST", path+"prepare", req, ""), 500)
			release()
			var state, progress string
			const getState = "SELECT g.status,s.status FROM af_data_gates g JOIN af_data_mapped_steps s USING (tenant_id,definition_id,operation_id) WHERE g.tenant_id=$1 AND g.definition_id=$2 AND g.operation_id=$3"
			checkState := func(gate, step string) {
				t.Helper()
				if err := db.QueryRowContext(f.ctx, getState, d.TenantID, d.ID, req.OperationID).Scan(&state, &progress); err != nil || state != gate || progress != step {
					t.Fatalf("expected platform gate %s and step %s", gate, step)
				}
			}
			checkState("preparing", "pending")
			b := d.Schema.StorageBinding
			table, err := readSourceTable(f.ctx, f.db, f.source, b.Namespace, b.Table)
			if err != nil || table.Signature == "" {
				t.Fatal("expected durable source DDL after lost progress")
			}
			activate := c.ActivateRequest{DefinitionID: d.ID, Digest: req.Digest, OperationID: req.OperationID}
			f.requireStatus(f.request("POST", path+"activate", activate, ""), 409)
			conflict := req
			conflict.OperationID = c.NewID()
			f.requireStatus(f.request("POST", path+"prepare", conflict, ""), 409)
			conflict = req
			conflict.PreviousDigest = digest(c.NewID())
			f.requireStatus(f.request("POST", path+"prepare", conflict, ""), 409)
			checkState("preparing", "pending")
			var group sync.WaitGroup
			var results [2]c.PrepareResult
			var failures [2]error
			start := make(chan struct{})
			for i := range results {
				group.Go(func() {
					<-start
					results[i], failures[i] = f.h.prepareMapped(f.ctx, req)
				})
			}
			close(start)
			group.Wait()
			for i, result := range results {
				if failures[i] != nil || result.Status != "prepared" || len(result.Statements) != 0 {
					t.Fatalf("recovery %d did not reuse source DDL: %T", i, failures[i])
				}
			}
			checkState("prepared", "prepared")
			setStep := func(value string) {
				t.Helper()
				if _, err := db.ExecContext(f.ctx, "UPDATE af_data_mapped_steps SET status=$1 WHERE tenant_id=$2 AND operation_id=$3", value, d.TenantID, req.OperationID); err != nil {
					t.Fatal(err)
				}
			}
			setStep("pending")
			f.requireStatus(f.request("POST", path+"activate", activate, ""), 409)
			checkState("prepared", "pending")
			setStep("prepared")
			changeKey := func(key string) {
				t.Helper()
				if _, err := db.ExecContext(f.ctx, "UPDATE af_data_mapped_steps SET table_key=$1 WHERE tenant_id=$2 AND operation_id=$3", key, d.TenantID, req.OperationID); err != nil {
					t.Fatal(err)
				}
			}
			var key string
			if err := db.QueryRowContext(f.ctx, "SELECT table_key FROM af_data_mapped_steps WHERE tenant_id=$1 AND operation_id=$2", d.TenantID, req.OperationID).Scan(&key); err != nil {
				t.Fatal(err)
			}
			changeKey(digest(c.NewID()))
			f.requireStatus(f.request("POST", path+"activate", activate, ""), 409)
			changeKey(key)
			f.checkMappedCapabilities(false, "mapping_unavailable")
			for range 2 {
				f.requireStatus(f.request("POST", path+"activate", activate, ""), 200)
			}
			checkState("ready", "prepared")
			after, err := readSourceTable(f.ctx, f.db, f.source, b.Namespace, b.Table)
			if err != nil || after.Signature != table.Signature {
				t.Fatal("replaying the operation changed the source catalog")
			}
			f.updateAndDeleteMappedRow(f.createMappedWriteRow("9007199254740993.1234"))
		})
	}
}
