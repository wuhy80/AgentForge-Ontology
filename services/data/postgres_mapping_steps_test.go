package data

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// A compatible addition keeps the original single-table binding. Corrupt only
// the secondary step so checking the primary or just counting rows cannot pass.
func TestPostgreSQLMappedStepOwnership(t *testing.T) {
	runMappedSourcePairs(t, "postgresql", func(t *testing.T, f *mappedIntegrationFixture) {
		for _, mode := range []string{"schema_2_db", "db_2_schema"} {
			suffix := strings.ReplaceAll(c.NewID(), "-", "")
			primary, secondary := "step_main_"+suffix, "step_extra_"+suffix
			if mode == "schema_2_db" {
				f.dropOnCleanup(0, primary)
				f.dropOnCleanup(1, secondary)
			} else {
				f.createTable(0, primary, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,code VARCHAR(255) NOT NULL,department VARCHAR(255) NOT NULL,PRIMARY KEY(tenant,id)")
				f.createTable(1, secondary, "tenant VARCHAR(128) NOT NULL,equipment_id BIGINT NOT NULL,amount DECIMAL(20,4) NOT NULL,PRIMARY KEY(tenant,equipment_id)")
			}
			checkMappedStepOwnership(t, f, f.definition(primary, secondary, mode))
		}
	})
	for _, driver := range []string{"mysql", "postgresql"} {
		t.Run(driver, func(t *testing.T) {
			f := newMappedWritePlatformFixture(t, "postgresql", driver, "dedicated", "")
			f.publishMappedWriteHTTP()
			checkInitializedMappingExpansion(t, f)
			f.bindDedicatedReverseTable()
			f.publishMappedWriteHTTP()
			checkInitializedMappingExpansion(t, f)
		})
	}
}

func checkMappedStepOwnership(t *testing.T, f *mappedIntegrationFixture, d c.Definition) {
	t.Helper()
	single := cloneMigrationDefinition(d)
	single.Schema.Properties = single.Schema.Properties[:2]
	first := c.NewID()
	if w := f.prepare(single, "", first); w.Code != 200 {
		t.Fatalf("%s: single-table prepare returned %d", d.Schema.Mode, w.Code)
	}
	f.activate(single, first)
	operation, previous := c.NewID(), digest(single)
	if w := f.prepare(d, previous, operation); w.Code != 200 {
		t.Fatalf("%s: compatible projection prepare returned %d", d.Schema.Mode, w.Code)
	}
	f.mu.Lock()
	f.current[d.ID] = c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
	f.mu.Unlock()

	m := d.Schema.Properties[2].Mapping
	secondary := mappedTable{source: f.sources[1], namespace: m.Namespace, name: m.Table}
	key := digest(secondary.locator())
	activate := c.ActivateRequest{DefinitionID: d.ID, OperationID: operation, Digest: digest(d)}
	reject := func(wantGate string) {
		t.Helper()
		w := f.request("POST", "/internal/publications/activate", activate, true)
		if w.Code != 409 || mutationDecode[c.Error](t, w).Code != "publication_conflict" {
			t.Fatalf("%s: invalid secondary step accepted or misclassified, status=%d", d.Schema.Mode, w.Code)
		}
		var status string
		const gate = "SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=? AND operation_id=?"
		if err := f.platformRow(gate, d.TenantID, d.ID, operation).Scan(&status); err != nil || status != wantGate {
			t.Fatalf("rejected activation changed the %s gate", wantGate)
		}
	}
	const step = " WHERE tenant_id=? AND operation_id=? AND table_key=?"
	const update = "UPDATE af_data_mapped_steps SET definition_id=?,status=?" + step
	set := func(owner, status string) {
		t.Helper()
		f.changePlatformRow(t, update, owner, status, d.TenantID, operation, key)
	}
	set(d.ID, "pending")
	reject("prepared")
	set(c.NewID(), "prepared")
	reject("prepared")
	f.changePlatformRow(t, "DELETE FROM af_data_mapped_steps"+step, d.TenantID, operation, key)
	reject("prepared")
	// Replaying a durable preparation must not silently replace lost claims.
	const phase = "UPDATE af_data_gates SET status=? WHERE tenant_id=? AND definition_id=? AND operation_id=?"
	f.changePlatformRow(t, phase, "preparing", d.TenantID, d.ID, operation)
	if w := f.prepare(d, previous, operation); w.Code != 500 {
		t.Fatalf("missing recovery step should keep admission closed, status=%d", w.Code)
	}
	f.changePlatformRow(t, phase, "prepared", d.TenantID, d.ID, operation)
	const insert = "INSERT INTO af_data_mapped_steps(tenant_id,operation_id,table_key,definition_id,status) VALUES(?,?,?,?,'prepared')"
	f.changePlatformRow(t, insert, d.TenantID, operation, key, d.ID)
	f.activate(d, operation)
	set(c.NewID(), "prepared")
	reject("ready")
	if w := f.prepare(d, previous, operation); w.Code != 409 {
		t.Fatalf("ready replay accepted foreign step, status=%d", w.Code)
	}
	next := cloneMigrationDefinition(d)
	next.Schema.Properties[2].Name = "调整后采购价"
	if w := f.prepare(next, digest(d), c.NewID()); w.Code != 409 {
		t.Fatalf("compatible change accepted foreign baseline step, status=%d", w.Code)
	}
	set(d.ID, "prepared")
	f.activate(d, operation)
	rename := c.NewID()
	w := f.prepare(next, digest(d), rename)
	if w.Code != 200 || len(mutationDecode[c.PrepareResult](t, w).Statements) != 0 {
		t.Fatalf("compatible rename should require no DDL, status=%d", w.Code)
	}
	f.activate(next, rename)
}

func checkInitializedMappingExpansion(t *testing.T, f *mappedWriteFixture) {
	t.Helper()
	d := f.current.Definition
	next := cloneMigrationDefinition(d)
	name := "step_extra_" + strings.ReplaceAll(c.NewID(), "-", "")
	quoted, err := sourceQuote(f.source.Driver, name)
	if err != nil {
		t.Fatal(err)
	}
	if d.Schema.Mode == "db_2_schema" {
		if _, err := f.db.ExecContext(f.ctx, "CREATE TABLE "+quoted+" (id VARCHAR(36) PRIMARY KEY, note VARCHAR(255))"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if _, err := f.db.ExecContext(f.ctx, "DROP TABLE IF EXISTS "+quoted); err != nil {
			t.Error(err)
		}
	})
	next.Schema.Properties = append(next.Schema.Properties, c.Property{
		ID: c.NewID(), Name: "附加说明", DataType: "string", Nullable: true,
		Mapping: &c.PropertyMapping{DataSourceID: f.source.ID, Table: name, Column: "note", KeyColumn: "id"},
	})
	req := c.PrepareRequest{Definition: next, OperationID: c.NewID(), PreviousDigest: f.current.ETag, Digest: digest(next)}
	const path = "/internal/publications/"
	// Successful preview does not reserve the old gate. Enabling writes
	// between preview and prepare must invalidate this same candidate.
	f.requireStatus(f.request("POST", path+"preview", req, ""), 200)
	if err := InitializeMappedWrites(f.ctx, f.cfg, d.TenantID, d.ID); err != nil {
		t.Fatal(err)
	}
	const where = " WHERE tenant_id=? AND schema_id=?"
	for _, status := range []string{"ready", "blocked"} {
		preview, code := 422, "unsupported_migration"
		if status == "blocked" {
			query := sourceControlSQL(f.source.Driver, "UPDATE af_source_write_gates SET status='blocked'"+where)
			if _, err := f.db.ExecContext(f.ctx, query, d.TenantID, d.ID); err != nil {
				t.Fatal(err)
			}
			preview, code = 409, "mapped_write_recovery_required"
		}
		for _, phase := range []string{"preview", "prepare"} {
			want := 422
			if phase == "preview" {
				want = preview
			}
			w := f.request("POST", path+phase, req, "")
			f.requireStatus(w, want)
			if mutationDecode[c.Error](t, w).Code != code {
				t.Fatalf("%s: wrong rejection for %s source gate", phase, status)
			}
		}
		var actual, state, operation string
		query := sourceControlSQL(f.source.Driver, "SELECT definition_digest,status,operation_id FROM af_source_write_gates"+where)
		if err := f.db.QueryRowContext(f.ctx, query, d.TenantID, d.ID).Scan(&actual, &state, &operation); err != nil || actual != req.PreviousDigest || state != status || operation != "initialize" {
			t.Fatalf("rejection modified the %s source gate", status)
		}
		const gate = `SELECT digest,status,EXISTS(SELECT FROM af_data_mapped_steps WHERE tenant_id=$1 AND operation_id=$3)
			FROM af_data_gates WHERE tenant_id=$1 AND definition_id=$2`
		var reserved bool
		if err := f.cfg.Engine.DB().QueryRowContext(f.ctx, gate, d.TenantID, d.ID, req.OperationID).Scan(&actual, &state, &reserved); err != nil || actual != req.PreviousDigest || state != "ready" || reserved {
			t.Fatal("rejection replaced the platform mapping or reserved steps")
		}
	}
}

// Exercise the actual locked lookup without a database, including the
// preparing phase where an owned pending step is legal but a missing one isn't.
func TestPostgreSQLMappedStepValidation(t *testing.T) {
	d, tables := mappedFixture()
	operation := c.NewID()
	primary := []driver.Value{digest(tables[0].locator()), d.ID, "prepared"}
	secondary := []driver.Value{digest(tables[1].locator()), d.ID, "prepared"}
	pending := []driver.Value{secondary[0], d.ID, "pending"}
	foreign := []driver.Value{secondary[0], c.NewID(), "prepared"}
	other := []driver.Value{digest(c.NewID()), d.ID, "prepared"}
	for _, tc := range []struct {
		name             string
		preparing, valid bool
		rows             [][]driver.Value
	}{
		{"complete", false, true, [][]driver.Value{secondary, primary}},
		{"recover", true, true, [][]driver.Value{primary, pending}},
		{"pending", false, false, [][]driver.Value{primary, pending}},
		{"missing", true, false, [][]driver.Value{primary}},
		{"foreign", true, false, [][]driver.Value{primary, foreign}},
		{"wrong-key", false, false, [][]driver.Value{primary, other}},
		{"extra", false, false, [][]driver.Value{primary, secondary, other}},
		{"blocked", true, false, [][]driver.Value{primary, {secondary[0], d.ID, "blocked"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sql.OpenDB(&pgPreflightProbe{query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if !strings.Contains(query, "FOR UPDATE") || len(args) != 2 || args[0].Value != d.TenantID || args[1].Value != operation {
					t.Fatal("expected locked steps for this tenant and operation")
				}
				return catalogRows([]string{"table_key", "definition_id", "status"}, tc.rows...), nil
			}})
			defer db.Close()
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			err = (&handler{}).verifyPostgresMappedSteps(t.Context(), tx, d, operation, tables, tc.preparing)
			var api *apiError
			if tc.valid && err != nil || !tc.valid && (!errors.As(err, &api) || api.code != "publication_conflict") {
				t.Fatalf("unexpected mapped step validation result: %v", err)
			}
		})
	}
}

// Inspect only the old primary, even when the added field uses a different
// driver. A permissions error on the gate is not a negative lookup.
func TestPostgreSQLMappedProjectionGate(t *testing.T) {
	d, tables := mappedFixture()
	old := cloneMigrationDefinition(d)
	old.Schema.Properties = []c.Property{old.Schema.Properties[0], old.Schema.Properties[2]}
	g := &mappedPublicationGate{
		operation: c.NewID(), digest: digest(old), status: "ready",
		raw: mappedDefinitionJSON(old), signature: storageSignature(old),
	}
	req := c.PrepareRequest{Definition: d, PreviousDigest: g.digest, OperationID: c.NewID(), Digest: digest(d)}
	if err := g.check(req, false, true); err != nil {
		t.Fatal(err)
	}
	platform := sql.OpenDB(&pgPreflightProbe{query: func(_ string, args []driver.NamedValue) (driver.Rows, error) {
		if len(args) != 2 || args[1].Value != g.operation {
			t.Fatal("expected the previous publication's steps")
		}
		return catalogRows([]string{"table_key", "definition_id", "status"},
			[]driver.Value{digest(tables[0].locator()), d.ID, "prepared"}), nil
	}})
	defer platform.Close()
	tx, err := platform.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	denied := errors.New("gate access denied")
	for _, status := range []string{"absent", "ready", "blocked", "unrecognized", "denied"} {
		t.Run(status, func(t *testing.T) {
			tables[0].db = sql.OpenDB(&pgPreflightProbe{query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if !strings.Contains(query, "FROM af_source_write_gates") || len(args) != 2 || args[0].Value != d.TenantID || args[1].Value != d.ID {
					t.Fatal("expected the primary write gate for this tenant and schema")
				}
				switch status {
				case "absent":
					return catalogRows([]string{"status"}), nil
				case "denied":
					return nil, denied
				default:
					return catalogRows([]string{"status"}, []driver.Value{status}), nil
				}
			}})
			defer tables[0].db.Close()
			err := (&handler{}).checkPostgresMappedChange(t.Context(), tx, g, d, tables)
			switch status {
			case "absent":
				if err != nil {
					t.Fatal(err)
				}
			case "denied":
				if !errors.Is(err, denied) {
					t.Fatal("lost gate visibility was ignored")
				}
			default:
				var api *apiError
				if !errors.As(err, &api) || status == "ready" && api.code != "unsupported_migration" || status != "ready" && api.code != "mapped_write_recovery_required" {
					t.Fatalf("unsafe projection transition: %v", err)
				}
			}
		})
	}
}
