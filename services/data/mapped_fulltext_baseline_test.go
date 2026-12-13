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

func TestMySQLForwardFulltextRejectsPreexistingTargetBeforeAdmission(t *testing.T) {
	for _, sourceGate := range []bool{true, false} {
		t.Run(map[bool]string{true: "initialized", false: "without-source-gate"}[sourceGate], func(t *testing.T) {
			f := newMappedWriteFixture(t)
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
			var platformBefore, platformAfter string
			if err := f.cfg.Engine.DB().QueryRow("SELECT CONCAT(operation_id,':',status,':',digest) FROM af_data_gates WHERE tenant_id=? AND definition_id=?", req.Definition.TenantID, req.Definition.ID).Scan(&platformBefore); err != nil {
				t.Fatal(err)
			}
			for _, call := range []func(context.Context, c.PrepareRequest) (c.PrepareResult, error){f.h.previewMapped, f.h.prepareMapped} {
				_, err := call(f.ctx, req)
				var failure *apiError
				if !errors.As(err, &failure) || failure.code != "source_drift" {
					t.Fatal("a new publication accepted an externally prebuilt target fulltext index", err)
				}
			}
			if fulltextSourceGateState(t, f) != gateBefore {
				t.Fatal("rejected drift changed the source write identity")
			}
			if err := f.cfg.Engine.DB().QueryRow("SELECT CONCAT(operation_id,':',status,':',digest) FROM af_data_gates WHERE tenant_id=? AND definition_id=?", req.Definition.TenantID, req.Definition.ID).Scan(&platformAfter); err != nil || platformAfter != platformBefore {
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
	f := newMappedWriteFixture(t)
	if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{strings.Repeat("0", 64), ""} {
		if _, err := f.db.Exec("UPDATE af_source_write_gates SET catalog_signature=? WHERE tenant_id=? AND schema_id=?", invalid, f.source.TenantID, f.current.Definition.ID); err != nil {
			t.Fatal(err)
		}
		before := fulltextSourceGateState(t, f)
		_, err := f.h.prepareMapped(f.ctx, fulltextAppendRequest(f))
		var failure *apiError
		if !errors.As(err, &failure) || failure.code != "source_drift" || fulltextSourceGateState(t, f) != before {
			t.Fatal("a new publication blessed an unrelated stale or empty source signature", err)
		}
	}
}

func TestMySQLForwardFulltextPartialDDLOnlyResumesOriginalOperation(t *testing.T) {
	f := newMappedWriteFixture(t)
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
	if _, err := f.h.prepareMapped(f.ctx, req); err == nil {
		t.Fatal("actual second FULLTEXT CREATE should fail on UTF16")
	}
	var count int
	if err := f.db.QueryRow("SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema=? AND table_name=? AND index_type='FULLTEXT'", f.source.Database, req.Definition.Schema.StorageBinding.Table).Scan(&count); err != nil || count != 1 {
		t.Fatal("test did not reach a real partially applied fulltext shape", err)
	}
	var state string
	if err := f.cfg.Engine.DB().QueryRow("SELECT CONCAT(operation_id,':',status,':',digest) FROM af_data_gates WHERE tenant_id=? AND definition_id=?", req.Definition.TenantID, req.Definition.ID).Scan(&state); err != nil || !strings.HasPrefix(state, req.OperationID+":preparing:"+req.Digest) {
		t.Fatal("partial DDL lost the durable original platform operation")
	}
	other := req
	other.OperationID = c.NewID()
	if _, err := f.h.prepareMapped(f.ctx, other); err == nil {
		t.Fatal("a new operation took over partially prepared target indexes")
	}
	// Repair only the test source's incompatible charset, preserving its old
	// values. Recovery must create the missing index without rebuilding the first.
	if _, err := f.db.Exec("ALTER TABLE " + table + " MODIFY code varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL"); err != nil {
		t.Fatal(err)
	}
	prepared, err := f.h.prepareMapped(f.ctx, req)
	if err != nil || len(prepared.Statements) != 1 || !strings.Contains(prepared.Statements[0], physical("ix_", req.Definition.Schema.Indexes[len(req.Definition.Schema.Indexes)-1].ID)) {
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
