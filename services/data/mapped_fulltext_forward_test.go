package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func forwardFulltextDefinition(d *c.Definition) {
	d.Schema.Indexes = append(d.Schema.Indexes, c.Index{ID: c.NewID(), Name: "私有正文全文", Type: "fulltext", FieldIDs: []string{d.Schema.Properties[2].ID}})
}

func decodeForwardSearch(t *testing.T, f *mappedWriteFixture, text string) c.SearchResult {
	t.Helper()
	w := f.request("POST", "/data/search", c.SearchRequest{Text: text, SchemaIDs: []string{f.current.Definition.ID}, Limit: 25}, "")
	f.requireStatus(w, 200)
	var result c.SearchResult
	if json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatal("invalid forward fulltext result")
	}
	return result
}

func TestMySQLForwardFulltextCreationCRUDAndAuthorization(t *testing.T) {
	f := mappedWriteSourceFixture(t, "mysql", "column", "", forwardFulltextDefinition)
	if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
		t.Fatal(err)
	}
	create := func(code, body string) c.Instance {
		values := f.values(code, "1.0000")
		values[f.hidden] = raw(body)
		w := f.request("POST", f.base(), c.WriteRequest{IdempotencyKey: c.NewID(), Values: values}, "")
		f.requireStatus(w, 201)
		var row c.Instance
		if json.Unmarshal(w.Body.Bytes(), &row) != nil {
			t.Fatal("write response invalid")
		}
		return row
	}
	first := create("公开", "知识图谱 the ontology 中文资料")
	second := create("隐藏", "知识图谱隐藏内容")
	if result := decodeForwardSearch(t, f, "the ontology"); len(result.Data) != 1 || result.Data[0].ID != first.ID {
		t.Fatal("source fulltext lost English stopwords")
	}
	if result := decodeForwardSearch(t, f, "知识图谱"); len(result.Data) != 2 {
		t.Fatal("new managed fulltext not populated")
	}
	baseAuth := f.cfg.Authorizer
	f.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, request c.AuthorizationRequest) (c.Decision, error) {
		decision, err := baseAuth.Authorize(ctx, p, request)
		if request.Operation == "instance.query" {
			decision.ReadFields = []string{f.hidden}
			decision.RowFilter = &c.Expression{Op: "ne", Field: f.code, Value: raw("隐藏")}
		}
		return decision, err
	})
	f.app = NewHandler(f.cfg)
	if result := decodeForwardSearch(t, f, "知识图谱"); len(result.Data) != 1 || result.Data[0].ID != first.ID || len(result.Data[0].Fields) != 1 || result.Data[0].Fields[0].FieldID != f.hidden {
		t.Fatal("forward fulltext ignored current row/column decision")
	}
	f.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, request c.AuthorizationRequest) (c.Decision, error) {
		decision, err := baseAuth.Authorize(ctx, p, request)
		if request.Operation == "instance.query" {
			decision.ReadFields = []string{f.code}
		}
		return decision, err
	})
	f.app = NewHandler(f.cfg)
	f.requireStatus(f.request("POST", "/data/search", c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{f.current.Definition.ID}, Limit: 10}, ""), 403)
	f.cfg.Authorizer = baseAuth
	f.app = NewHandler(f.cfg)
	var updated c.Instance
	w := f.request("PATCH", f.base()+"/"+first.ID, c.WriteRequest{Values: map[string]json.RawMessage{f.hidden: raw("更新为关系数据库")}}, first.ETag)
	f.requireStatus(w, 200)
	if json.Unmarshal(w.Body.Bytes(), &updated) != nil {
		t.Fatal("invalid patch")
	}
	if result := decodeForwardSearch(t, f, "知识图谱"); len(result.Data) != 1 || result.Data[0].ID != second.ID {
		t.Fatal("source update retained stale fulltext")
	}
	if result := decodeForwardSearch(t, f, "关系数据库"); len(result.Data) != 1 || result.Data[0].ID != first.ID {
		t.Fatal("source update missing new fulltext")
	}
	f.requireStatus(f.request("DELETE", f.base()+"/"+first.ID, nil, updated.ETag), 204)
	if result := decodeForwardSearch(t, f, "关系数据库"); len(result.Data) != 0 {
		t.Fatal("source deletion retained fulltext")
	}
	// The same physical table has a tenant column. Foreign rows do not become
	// visible merely because their fulltext index is shared by the engine.
	table := f.current.Definition.Schema.StorageBinding.Table
	if _, err := f.db.Exec("INSERT INTO "+quote(table)+" (tenant_id,id,code,amount,private_value) VALUES (?,?,?,'2.0000',?)", f.source.TenantID+"-foreign", c.NewID(), "foreign", "知识图谱外租户"); err != nil {
		t.Fatal(err)
	}
	if result := decodeForwardSearch(t, f, "知识图谱"); len(result.Data) != 1 || result.Data[0].ID != second.ID {
		t.Fatal("source tenant fulltext isolation failed")
	}
}

func TestMySQLForwardFulltextAppendPreparedFailureAndResume(t *testing.T) {
	f := newMappedWriteFixture(t)
	if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
		t.Fatal(err)
	}
	values := f.values("alpha", "9007199254740993.1000")
	values[f.hidden] = raw("知识图谱 the ontology")
	write := c.WriteRequest{IdempotencyKey: "forward-fulltext-original", Values: values}
	created := f.request("POST", f.base(), write, "")
	f.requireStatus(created, 201)
	var row c.Instance
	_ = json.Unmarshal(created.Body.Bytes(), &row)
	previous := f.current
	encoded, _ := json.Marshal(previous.Definition)
	var next c.Definition
	_ = json.Unmarshal(encoded, &next)
	forwardFulltextDefinition(&next)
	next.Schema.Indexes = append(next.Schema.Indexes, c.Index{ID: c.NewID(), Name: "业务键全文", Type: "fulltext", FieldIDs: []string{f.code}})
	req := c.PrepareRequest{Definition: next, Digest: digest(next), PreviousDigest: previous.ETag, OperationID: c.NewID()}
	preview, err := f.h.previewMapped(f.ctx, req)
	if err != nil || len(preview.Statements) != 2 || !strings.Contains(strings.Join(preview.Statements, "\n"), "CREATE FULLTEXT INDEX") || !strings.Contains(strings.Join(preview.Statements, "\n"), "WITH PARSER ngram") {
		t.Fatal("forward preview missing exact fulltext DDL", err)
	}
	trigger := "ft_prepare_" + strings.ReplaceAll(c.NewID(), "-", "")[:16]
	if _, err := f.cfg.Engine.DB().Exec("CREATE TRIGGER " + quote(trigger) + " BEFORE UPDATE ON af_data_gates FOR EACH ROW BEGIN IF NEW.definition_id='" + next.ID + "' AND NEW.status='prepared' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic fulltext prepared receipt failure'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.cfg.Engine.DB().Exec("DROP TRIGGER IF EXISTS " + quote(trigger)) })
	if _, err = f.h.prepareMapped(f.ctx, req); err == nil {
		t.Fatal("prepared evidence fault did not interrupt publication")
	}
	var gate, sourceGate, sourceDigest string
	if err := f.cfg.Engine.DB().QueryRow("SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?", next.TenantID, next.ID).Scan(&gate); err != nil || gate == "ready" {
		t.Fatal("failed forward prepare exposed platform gate")
	}
	if err := f.db.QueryRow("SELECT status,definition_digest FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", next.TenantID, next.ID).Scan(&sourceGate, &sourceDigest); err != nil || sourceGate != "blocked" || sourceDigest != req.Digest {
		t.Fatal("failed forward prepare exposed source writes")
	}
	var name, shape string
	if err := f.db.QueryRow("SHOW CREATE TABLE "+quote(next.Schema.StorageBinding.Table)).Scan(&name, &shape); err != nil || strings.Count(shape, "FULLTEXT KEY") != 2 {
		t.Fatal("fulltext DDL was not completed before receipt failure")
	}
	if _, err := f.cfg.Engine.DB().Exec("DROP TRIGGER " + quote(trigger)); err != nil {
		t.Fatal(err)
	}
	recovered, err := f.h.prepareMapped(f.ctx, req)
	if err != nil || len(recovered.Statements) != 0 {
		t.Fatal("resume reapplied already complete source fulltext DDL", err)
	}
	f.mu.Lock()
	f.current = c.CurrentDefinition{Definition: next, ETag: req.Digest, Status: "active"}
	f.mu.Unlock()
	f.requireStatus(f.request("POST", "/internal/publications/activate", c.ActivateRequest{DefinitionID: next.ID, Digest: req.Digest, OperationID: req.OperationID}, ""), 200)
	var afterShape string
	if err := f.db.QueryRow("SHOW CREATE TABLE "+quote(next.Schema.StorageBinding.Table)).Scan(&name, &afterShape); err != nil || afterShape != shape {
		t.Fatal("recovery changed a completed physical table")
	}
	if result := decodeForwardSearch(t, f, "the ontology"); len(result.Data) != 1 || result.Data[0].ID != row.ID {
		t.Fatal("resumed index did not retain old content")
	}
	replay := f.request("POST", f.base(), write, "")
	f.requireStatus(replay, 200)
	var again c.Instance
	if json.Unmarshal(replay.Body.Bytes(), &again) != nil || again.ID != row.ID || again.ETag != row.ETag {
		t.Fatal("index migration changed existing source receipt or record ETag")
	}
	var count int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM af_source_write_receipts WHERE tenant_id=? AND schema_id=?", next.TenantID, next.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("index recovery duplicated write receipt")
	}
	tables, err := f.h.mappedTables(f.ctx, next, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMappedTables(tables)
	var signature string
	if err := f.db.QueryRow("SELECT status,catalog_signature FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", next.TenantID, next.ID).Scan(&sourceGate, &signature); err != nil || sourceGate != "ready" || signature != tables[0].catalog.Signature {
		t.Fatal("activated source write gate did not bind actual index catalog")
	}
}

func TestMySQLForwardFulltextWrongTypeParserAndLockRejected(t *testing.T) {
	f := mappedWriteSourceFixture(t, "mysql", "dedicated", "", forwardFulltextDefinition)
	d := f.current.Definition
	table := quote(d.Schema.StorageBinding.Table)
	index := d.Schema.Indexes[len(d.Schema.Indexes)-1]
	name := quote(physical("ix_", index.ID))
	for _, scenario := range []string{"ordinary", "parser"} {
		if _, err := f.db.Exec("ALTER TABLE " + table + " DROP INDEX " + name); err != nil {
			t.Fatal(err)
		}
		statement := "CREATE INDEX " + name + " ON " + table + " (private_value(32))"
		if scenario == "parser" {
			statement = "CREATE FULLTEXT INDEX " + name + " ON " + table + " (private_value)"
		}
		if _, err := f.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
		req := c.PrepareRequest{Definition: d, Digest: f.current.ETag, PreviousDigest: f.current.ETag, OperationID: c.NewID()}
		if _, err := f.h.previewMapped(f.ctx, req); err == nil {
			t.Fatalf("%s index accepted as managed ngram", scenario)
		}
		f.requireStatus(f.request("POST", "/data/search", c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{d.ID}, Limit: 1}, ""), 409)
		if _, err := f.db.Exec("ALTER TABLE " + table + " DROP INDEX " + name); err != nil {
			t.Fatal(err)
		}
		conn, err := f.db.Conn(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		restore, err := fulltextSession(f.ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.ExecContext(f.ctx, "CREATE FULLTEXT INDEX "+name+" ON "+table+" (private_value) WITH PARSER ngram")
		restore()
		_ = conn.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Concurrent source DDL cannot reuse the same original operation until its
	// lock owner releases the physical session.
	conn, err := f.db.Conn(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	lock := "af_mapped_ft_" + digest([]string{f.source.Database, d.Schema.StorageBinding.Table})[:48]
	var acquired int
	if err := conn.QueryRowContext(f.ctx, "SELECT GET_LOCK(?,0)", lock).Scan(&acquired); err != nil || acquired != 1 {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "SELECT RELEASE_LOCK(?)", lock)
	if _, err := f.h.prepareMapped(f.ctx, c.PrepareRequest{Definition: d, Digest: f.current.ETag, PreviousDigest: f.current.ETag, OperationID: c.NewID()}); err == nil {
		t.Fatal("source fulltext lock bypassed")
	}
	if _, err := f.db.Exec("ALTER TABLE " + table + " RENAME COLUMN private_value TO moved_value"); err != nil {
		t.Fatal(err)
	}
	f.requireStatus(f.request("POST", "/data/search", c.SearchRequest{Text: "知识图谱", SchemaIDs: []string{d.ID}, Limit: 1}, ""), 409)
}

func TestMySQLForwardFulltextAppendDrainsSourceTransactions(t *testing.T) {
	f := newMappedWriteFixture(t)
	if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
		t.Fatal(err)
	}
	previous := f.current
	encoded, _ := json.Marshal(previous.Definition)
	var next c.Definition
	_ = json.Unmarshal(encoded, &next)
	forwardFulltextDefinition(&next)
	req := c.PrepareRequest{Definition: next, Digest: digest(next), PreviousDigest: previous.ETag, OperationID: c.NewID()}
	entered, release := make(chan struct{}), make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- f.h.withMappedMutationStore(f.ctx, c.Principal{TenantID: f.source.TenantID, Subject: "fulltext-writer"}, previous, func(mutationStore) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	prepared := make(chan error, 1)
	go func() { _, err := f.h.prepareMapped(f.ctx, req); prepared <- err }()
	select {
	case err := <-prepared:
		close(release)
		t.Fatal("fulltext DDL did not drain an admitted source transaction", err)
	case <-time.After(150 * time.Millisecond):
	}
	var count int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=? AND table_name=? AND index_type='FULLTEXT'", f.source.Database, next.Schema.StorageBinding.Table).Scan(&count); err != nil || count != 0 {
		close(release)
		t.Fatal("fulltext DDL started before admitted source transaction completed", err)
	}
	close(release)
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	if err := <-prepared; err != nil {
		t.Fatal(err)
	}
	if err := f.h.withMappedMutationStore(f.ctx, c.Principal{TenantID: f.source.TenantID, Subject: "fulltext-writer"}, previous, func(mutationStore) error { return nil }); err == nil {
		t.Fatal("old source definition admitted writes after fulltext preparation")
	}
	f.mu.Lock()
	f.current = c.CurrentDefinition{Definition: next, ETag: req.Digest, Status: "active"}
	f.mu.Unlock()
	f.requireStatus(f.request("POST", "/internal/publications/activate", c.ActivateRequest{DefinitionID: next.ID, Digest: req.Digest, OperationID: req.OperationID}, ""), 200)
	ready, _, err := f.h.mappedMutationReadiness(f.ctx, f.current)
	if err != nil || !ready {
		t.Fatal("fulltext activation did not restore verified source write admission", err)
	}
}

func TestMySQLForwardFulltextRestoresSourceSession(t *testing.T) {
	f := mappedWriteSourceFixture(t, "mysql", "dedicated", "", forwardFulltextDefinition)
	tables, err := f.h.mappedTables(f.ctx, f.current.Definition, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMappedTables(tables)
	table := tables[0]
	table.db.SetMaxOpenConns(1)
	table.db.SetMaxIdleConns(1)
	var before bool
	if err := table.db.QueryRowContext(f.ctx, "SELECT @@SESSION.innodb_ft_enable_stopword").Scan(&before); err != nil {
		t.Fatal(err)
	}
	defer table.db.ExecContext(context.Background(), "SET SESSION innodb_ft_enable_stopword=?", before)
	for _, original := range []bool{true, false} {
		if _, err := table.db.ExecContext(f.ctx, "SET SESSION innodb_ft_enable_stopword=?", original); err != nil {
			t.Fatal(err)
		}
		conn, release, err := lockMappedFulltext(f.ctx, table)
		if err != nil {
			t.Fatal(err)
		}
		var during bool
		if err := conn.QueryRowContext(f.ctx, "SELECT @@SESSION.innodb_ft_enable_stopword").Scan(&during); err != nil || during {
			release()
			t.Fatal("source DDL session did not disable stopwords", err)
		}
		release()
		var after bool
		var owner sql.NullInt64
		lock := "af_mapped_ft_" + digest([]string{table.namespace, table.name})[:48]
		if err := table.db.QueryRowContext(f.ctx, "SELECT @@SESSION.innodb_ft_enable_stopword,IS_USED_LOCK(?)", lock).Scan(&after, &owner); err != nil || after != original || owner.Valid {
			t.Fatal("source session settings or named lock leaked into the pool", err)
		}
	}
}

func TestForwardFulltextStorageRequirements(t *testing.T) {
	for _, backend := range []struct{ name, driver, environment, code string }{
		{"wrong_ngram", "mysql", "MYSQL_INCOMPATIBLE_NGRAM_TEST_DSN", "unsupported_fulltext_parser"},
		{"postgresql", "postgresql", "FULLTEXT_POSTGRES_TEST_DSN", "search_storage_unsupported"},
	} {
		t.Run(backend.name, func(t *testing.T) {
			f := newMappedSourcePair(t, backend.driver, os.Getenv(backend.environment), "mysql", os.Getenv("MYSQL_TEST_DSN"))
			name := "unsupported_ft_" + strings.ReplaceAll(c.NewID(), "-", "")[:16]
			d := f.definition(name, name, "schema_2_db")
			for i := range d.Schema.Properties {
				d.Schema.Properties[i].Mapping = &c.PropertyMapping{DataSourceID: f.sources[0].ID, Column: []string{"code", "department", "amount"}[i]}
			}
			d.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "拒绝不支持的全文", Type: "fulltext", FieldIDs: []string{d.Schema.Properties[0].ID}}}
			h := &handler{cfg: f.config}
			req := c.PrepareRequest{Definition: d, Digest: digest(d), OperationID: c.NewID()}
			for _, check := range []func(context.Context, c.PrepareRequest) (c.PrepareResult, error){h.previewMapped, h.prepareMapped} {
				_, err := check(f.ctx, req)
				var failure *apiError
				if !errors.As(err, &failure) || failure.code != backend.code || failure.status != 422 {
					t.Fatalf("unsupported source did not fail closed before DDL: %v", err)
				}
			}
			var count int
			if err := f.engine.DB().QueryRow("SELECT COUNT(*) FROM af_data_gates WHERE tenant_id=? AND definition_id=?", d.TenantID, d.ID).Scan(&count); err != nil || count != 0 {
				t.Fatal("unsupported fulltext backend acquired a publication gate", err)
			}
		})
	}
}
