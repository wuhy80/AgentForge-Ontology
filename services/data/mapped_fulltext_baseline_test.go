package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func fulltextAppendRequest(f *mappedWriteFixture) c.PrepareRequest {
	encoded, _ := json.Marshal(f.current.Definition)
	var next c.Definition
	_ = json.Unmarshal(encoded, &next)
	forwardFulltextDefinition(&next)
	return c.PrepareRequest{Definition: next, Digest: digest(next), PreviousDigest: f.current.ETag, OperationID: c.NewID()}
}

func fulltextSourceGateState(t *testing.T, f *mappedWriteFixture) string {
	t.Helper()
	var digest, status, operation, signature string
	err := f.db.QueryRow("SELECT definition_digest,status,operation_id,catalog_signature FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", f.source.TenantID, f.current.Definition.ID).Scan(&digest, &status, &operation, &signature)
	if errors.Is(err, sql.ErrNoRows) {
		return "absent"
	}
	if err != nil {
		t.Fatal(err)
	}
	return digest + ":" + status + ":" + operation + ":" + signature
}

func newFulltextBaselineFixture(t *testing.T, platformDriver string) *mappedWriteFixture {
	t.Helper()
	f := newMappedWritePlatformFixture(t, platformDriver, "mysql", "dedicated", "")
	req := c.PrepareRequest{Definition: f.current.Definition, Digest: f.current.ETag, OperationID: c.NewID()}
	f.requireStatus(f.request("POST", "/internal/publications/prepare", req, ""), 200)
	f.requireStatus(f.request("POST", "/internal/publications/activate", c.ActivateRequest{DefinitionID: req.Definition.ID, Digest: req.Digest, OperationID: req.OperationID}, ""), 200)
	return f
}

type fulltextPublicationState struct {
	operation, status, digest, previous, step string
}

func fulltextPlatformState(t *testing.T, f *mappedWriteFixture) fulltextPublicationState {
	t.Helper()
	const query = "SELECT g.operation_id,g.status,g.digest,g.previous_digest,s.status FROM af_data_gates g JOIN af_data_mapped_steps s USING (tenant_id,definition_id,operation_id) WHERE g.tenant_id=? AND g.definition_id=?"
	var state fulltextPublicationState
	if err := f.cfg.Engine.DB().QueryRowContext(f.ctx, f.h.platformBind(query), f.source.TenantID, f.current.Definition.ID).Scan(&state.operation, &state.status, &state.digest, &state.previous, &state.step); err != nil {
		t.Fatal(err)
	}
	return state
}

func rejectFulltextBaselineDrift(t *testing.T, f *mappedWriteFixture, req c.PrepareRequest) {
	t.Helper()
	for _, call := range []func(context.Context, c.PrepareRequest) (c.PrepareResult, error){f.h.previewMapped, f.h.prepareMapped} {
		_, err := call(f.ctx, req)
		var failure *apiError
		if !errors.As(err, &failure) || failure.status != 422 || failure.code != "source_drift" {
			t.Fatal("expected source drift before fulltext admission", err)
		}
	}
}

func TestForwardFulltextTwoConnectionPool(t *testing.T) {
	for _, platform := range []string{"mysql", "postgresql"} {
		for _, initialized := range []bool{false, true} {
			mode := "no_gate"
			if initialized {
				mode = "initialized"
			}
			t.Run(platform+"/"+mode, func(t *testing.T) {
				f := newFulltextBaselineFixture(t, platform)
				if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
					t.Fatal(err)
				}
				if !initialized {
					if _, err := f.db.Exec("DELETE FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", f.source.TenantID, f.current.Definition.ID); err != nil {
						t.Fatal(err)
					}
				}
				req := fulltextAppendRequest(f)
				gate, err := f.h.readMappedPublicationGate(f.ctx, nil, req.Definition, false)
				if err != nil {
					t.Fatal(err)
				}
				tables, err := f.h.mappedTables(f.ctx, req.Definition, true)
				if err != nil {
					t.Fatal(err)
				}
				defer closeMappedTables(tables)
				db := tables[0].db
				db.SetMaxOpenConns(2)
				ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
				defer cancel()
				conn, release, err := lockMappedFulltext(ctx, tables[0])
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				before := db.Stats().WaitCount
				closed, err := f.h.blockMappedWriteGate(ctx, req, tables, gate, conn)
				if err != nil || closed != initialized || db.Stats().WaitCount != before {
					t.Fatalf("two connections must suffice for source admission: closed=%t, err=%v", closed, err)
				}
				// Check committed state from a different connection. The MySQL
				// named lock must survive the gate transaction until DDL ends.
				state := fulltextSourceGateState(t, f)
				if initialized && !strings.HasPrefix(state, req.Digest+":blocked:"+req.OperationID+":") || !initialized && state != "absent" {
					t.Fatal("unexpected source gate after commit")
				}
				var owns int
				if err := conn.QueryRowContext(ctx, "SELECT IS_USED_LOCK(?)=CONNECTION_ID()", mappedFulltextLockName(tables[0])).Scan(&owns); err != nil || owns != 1 {
					t.Fatalf("source session lost its named lock: %v", err)
				}
			})
		}
	}
}

func TestMySQLForwardFulltextRejectsPreexistingTargetBeforeAdmission(t *testing.T) {
	checkForwardFulltextPreexistingTarget(t, "mysql")
}

func TestPostgreSQLForwardFulltextRejectsPreexistingTargetBeforeAdmission(t *testing.T) {
	checkForwardFulltextPreexistingTarget(t, "postgresql")
}

func checkForwardFulltextPreexistingTarget(t *testing.T, platformDriver string) {
	t.Helper()
	t.Run("first-publication", func(t *testing.T) {
		f := newMappedWritePlatformFixture(t, platformDriver, "mysql", "dedicated", "", forwardFulltextDefinition)
		d := f.current.Definition
		req := c.PrepareRequest{Definition: d, Digest: f.current.ETag, OperationID: c.NewID()}
		preview, err := f.h.previewMapped(f.ctx, req)
		plan := preview.Statements
		if err != nil || len(plan) < 2 || !strings.HasPrefix(plan[len(plan)-1], "CREATE FULLTEXT INDEX ") {
			t.Fatal("expected initial table and fulltext DDL", err)
		}
		// Reproduce the managed owner and index names outside publication.
		// Neither a partially built nor a complete table proves prior admission.
		for i, statement := range plan {
			if _, err := f.db.ExecContext(f.ctx, statement); err != nil {
				t.Fatal(err)
			}
			if i < len(plan)-2 {
				continue
			}
			b := d.Schema.StorageBinding
			before, err := readSourceTable(f.ctx, f.db, f.source, b.Namespace, b.Table)
			if err != nil || before.Signature == "" {
				t.Fatal("missing prebuilt source table", err)
			}
			rejectFulltextBaselineDrift(t, f, req)
			after, err := readSourceTable(f.ctx, f.db, f.source, b.Namespace, b.Table)
			if err != nil || after.Signature != before.Signature {
				t.Fatal("first publication changed a prebuilt source table", err)
			}
			for _, table := range []string{"af_data_gates", "af_data_mapped_steps", "af_data_mapped_targets"} {
				query := "SELECT COUNT(*) FROM " + table + " WHERE tenant_id=? AND definition_id=?"
				var count int
				if err := f.cfg.Engine.DB().QueryRowContext(f.ctx, f.h.platformBind(query), d.TenantID, d.ID).Scan(&count); err != nil || count != 0 {
					t.Fatalf("first publication left a reservation in %s: %v", table, err)
				}
			}
		}
	})
	for _, sourceGate := range []bool{true, false} {
		t.Run(map[bool]string{true: "initialized", false: "without-source-gate"}[sourceGate], func(t *testing.T) {
			f := newFulltextBaselineFixture(t, platformDriver)
			if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
				t.Fatal(err)
			}
			values := f.values("alpha", "9007199254740993.1000")
			values[f.hidden] = raw("知识图谱 the ontology")
			created := f.request("POST", f.base(), c.WriteRequest{IdempotencyKey: "baseline-original", Values: values}, "")
			f.requireStatus(created, 201)
			var row c.Instance
			if json.Unmarshal(created.Body.Bytes(), &row) != nil {
				t.Fatal("missing original source row")
			}
			if !sourceGate {
				if _, err := f.db.Exec("DELETE FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", f.source.TenantID, f.current.Definition.ID); err != nil {
					t.Fatal(err)
				}
			}
			req := fulltextAppendRequest(f)
			index := req.Definition.Schema.Indexes[len(req.Definition.Schema.Indexes)-1]
			conn, err := f.db.Conn(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			var before bool
			if err := conn.QueryRowContext(f.ctx, "SELECT @@SESSION.innodb_ft_enable_stopword").Scan(&before); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(f.ctx, "SET SESSION innodb_ft_enable_stopword=ON"); err != nil {
				t.Fatal(err)
			}
			_, createErr := conn.ExecContext(f.ctx, "CREATE FULLTEXT INDEX "+quote(physical("ix_", index.ID))+" ON "+quote(req.Definition.Schema.StorageBinding.Table)+" (private_value) WITH PARSER ngram")
			_, restoreErr := conn.ExecContext(f.ctx, "SET SESSION innodb_ft_enable_stopword=?", before)
			_ = conn.Close()
			if createErr != nil || restoreErr != nil {
				t.Fatal("could not create exact target index outside the publication")
			}
			gateBefore := fulltextSourceGateState(t, f)
			platformBefore := fulltextPlatformState(t, f)
			rejectFulltextBaselineDrift(t, f, req)
			if fulltextSourceGateState(t, f) != gateBefore {
				t.Fatal("rejected drift changed the source write identity")
			}
			if fulltextPlatformState(t, f) != platformBefore {
				t.Fatal("rejected drift replaced the platform operation")
			}
			var id, text string
			var count int
			if err := f.db.QueryRow("SELECT id,private_value FROM "+quote(req.Definition.Schema.StorageBinding.Table)).Scan(&id, &text); err != nil || id != row.ID || text != "知识图谱 the ontology" {
				t.Fatal("rejected drift changed original business data")
			}
			if err := f.db.QueryRow("SELECT COUNT(*) FROM af_source_write_receipts WHERE tenant_id=? AND schema_id=?", req.Definition.TenantID, req.Definition.ID).Scan(&count); err != nil || count != 1 {
				t.Fatal("rejected drift changed existing receipts")
			}
			if err := f.db.QueryRow("SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=? AND table_name=? AND index_name=? AND index_type='FULLTEXT'", f.source.Database, req.Definition.Schema.StorageBinding.Table, physical("ix_", index.ID)).Scan(&count); err != nil || count != 1 {
				t.Fatal("rejected drift dropped or replaced the unknown index")
			}
		})
	}
}

func TestMySQLForwardFulltextRejectsStaleSourceSignature(t *testing.T) {
	checkForwardFulltextStaleSourceSignature(t, "mysql")
}

func TestPostgreSQLForwardFulltextRejectsStaleSourceSignature(t *testing.T) {
	checkForwardFulltextStaleSourceSignature(t, "postgresql")
}

func checkForwardFulltextStaleSourceSignature(t *testing.T, platformDriver string) {
	t.Helper()
	f := newFulltextBaselineFixture(t, platformDriver)
	if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
		t.Fatal(err)
	}
	platformBefore := fulltextPlatformState(t, f)
	for _, invalid := range []string{strings.Repeat("0", 64), ""} {
		if _, err := f.db.Exec("UPDATE af_source_write_gates SET catalog_signature=? WHERE tenant_id=? AND schema_id=?", invalid, f.source.TenantID, f.current.Definition.ID); err != nil {
			t.Fatal(err)
		}
		before := fulltextSourceGateState(t, f)
		_, err := f.h.prepareMapped(f.ctx, fulltextAppendRequest(f))
		var failure *apiError
		if !errors.As(err, &failure) || failure.status != 422 || failure.code != "source_drift" || fulltextSourceGateState(t, f) != before || fulltextPlatformState(t, f) != platformBefore {
			t.Fatal("a new publication blessed an unrelated stale or empty source signature", err)
		}
	}
}

func TestMySQLForwardFulltextPartialDDLOnlyResumesOriginalOperation(t *testing.T) {
	checkForwardFulltextPartialDDL(t, "mysql")
}

func TestPostgreSQLForwardFulltextPartialDDLOnlyResumesOriginalOperation(t *testing.T) {
	checkForwardFulltextPartialDDL(t, "postgresql")
}

func checkForwardFulltextPartialDDL(t *testing.T, platformDriver string) {
	t.Helper()
	f := newFulltextBaselineFixture(t, platformDriver)
	table := quote(f.current.Definition.Schema.StorageBinding.Table)
	// MySQL rejects FULLTEXT on UTF16. The first ordinary text index can be
	// created, while the second actually fails inside the database engine.
	if _, err := f.db.Exec("ALTER TABLE " + table + " MODIFY code varchar(255) CHARACTER SET utf16 NOT NULL"); err != nil {
		t.Fatal(err)
	}
	originalID := c.NewID()
	if _, err := f.db.Exec("INSERT INTO "+table+" (id,code,amount,private_value) VALUES (?,?,?,?)", originalID, "alpha", "9007199254740993.1000", "知识图谱 the ontology"); err != nil {
		t.Fatal(err)
	}
	req := fulltextAppendRequest(f)
	req.Definition.Schema.Indexes = append(req.Definition.Schema.Indexes, c.Index{ID: c.NewID(), Name: "业务键全文", Type: "fulltext", FieldIDs: []string{f.code}})
	req.Digest = digest(req.Definition)
	indexes := req.Definition.Schema.Indexes
	first := physical("ix_", indexes[len(indexes)-2].ID)
	second := physical("ix_", indexes[len(indexes)-1].ID)
	preview, err := f.h.previewMapped(f.ctx, req)
	if err != nil || len(preview.Statements) != 2 || !strings.Contains(preview.Statements[0], first) || !strings.Contains(preview.Statements[1], second) {
		t.Fatal("expected the UTF16 index to be the second fulltext DDL", err)
	}
	f.requireStatus(f.request("POST", "/internal/publications/prepare", req, ""), 500)
	var count int
	var name string
	if err := f.db.QueryRow("SELECT COUNT(DISTINCT index_name),MIN(index_name) FROM information_schema.statistics WHERE table_schema=? AND table_name=? AND index_type='FULLTEXT'", f.source.Database, req.Definition.Schema.StorageBinding.Table).Scan(&count, &name); err != nil || count != 1 || name != first {
		t.Fatal("expected only the first fulltext index after partial DDL", err)
	}
	pending := fulltextPublicationState{operation: req.OperationID, status: "preparing", digest: req.Digest, previous: req.PreviousDigest, step: "pending"}
	if fulltextPlatformState(t, f) != pending {
		t.Fatal("partial DDL lost the durable original platform operation or pending step")
	}
	// PostgreSQL checks ownership before opening the source. MySQL checks
	// the previous fulltext baseline before reserving the platform gate.
	wantStatus, wantCode := 422, "source_drift"
	if platformDriver == "postgresql" {
		wantStatus, wantCode = 409, "publication_conflict"
	}
	rejectTakeover := func() {
		t.Helper()
		other := req
		other.OperationID = c.NewID()
		_, err := f.h.prepareMapped(f.ctx, other)
		var failure *apiError
		if !errors.As(err, &failure) || failure.status != wantStatus || failure.code != wantCode || fulltextPlatformState(t, f) != pending {
			t.Fatal("a different operation was not rejected before partial DDL recovery", err)
		}
	}
	rejectTakeover()
	// Repair only the incompatible charset. Repeat the ownership check when
	// the missing CREATE can succeed, then resume the original operation.
	if _, err := f.db.Exec("ALTER TABLE " + table + " MODIFY code varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL"); err != nil {
		t.Fatal(err)
	}
	rejectTakeover()
	prepared, err := f.h.prepareMapped(f.ctx, req)
	if err != nil || prepared.OperationID != req.OperationID || prepared.Status != "prepared" || len(prepared.Statements) != 1 || prepared.Statements[0] != preview.Statements[1] {
		t.Fatal("original recovery did not complete only the missing fulltext index", err)
	}
	f.mu.Lock()
	f.current = c.CurrentDefinition{Definition: req.Definition, ETag: req.Digest, Status: "active"}
	f.mu.Unlock()
	f.requireStatus(f.request("POST", "/internal/publications/activate", c.ActivateRequest{DefinitionID: req.Definition.ID, Digest: req.Digest, OperationID: req.OperationID}, ""), 200)
	if result := decodeForwardSearch(t, f, "the ontology"); len(result.Data) != 1 || result.Data[0].ID != originalID {
		t.Fatal("partial DDL recovery changed original data or lost stopwords")
	}
	var text string
	if err := f.db.QueryRow("SELECT private_value FROM "+table+" WHERE id=?", originalID).Scan(&text); err != nil || text != "知识图谱 the ontology" {
		t.Fatal("partial DDL recovery changed original source values")
	}
}

type fulltextRestoreFailureDriver struct{ opens atomic.Int32 }
type fulltextRestoreFailureConn struct{ owner *fulltextRestoreFailureDriver }
type fulltextRestoreFailureRows struct{ done bool }

func (d *fulltextRestoreFailureDriver) Open(string) (driver.Conn, error) {
	d.opens.Add(1)
	return &fulltextRestoreFailureConn{owner: d}, nil
}
func (*fulltextRestoreFailureConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (*fulltextRestoreFailureConn) Close() error { return nil }
func (*fulltextRestoreFailureConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}
func (*fulltextRestoreFailureConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &fulltextRestoreFailureRows{}, nil
}
func (*fulltextRestoreFailureConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "=?") {
		return nil, errors.New("synthetic session restore failure")
	}
	return driver.RowsAffected(0), nil
}
func (*fulltextRestoreFailureRows) Columns() []string { return []string{"size", "stopwords"} }
func (*fulltextRestoreFailureRows) Close() error      { return nil }
func (r *fulltextRestoreFailureRows) Next(values []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	values[0], values[1] = int64(2), true
	return nil
}

func TestFulltextSessionRestoreFailureDiscardsConnection(t *testing.T) {
	d := &fulltextRestoreFailureDriver{}
	name := "fulltext-restore-" + c.NewID()
	sql.Register(name, d)
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	restore, err := fulltextSession(context.Background(), conn)
	if err != nil {
		t.Fatal(err)
	}
	restore()
	_ = conn.Close()
	next, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_ = next.Close()
	if d.opens.Load() != 2 {
		t.Fatal("a session whose restore failed was returned to the connection pool")
	}
}
