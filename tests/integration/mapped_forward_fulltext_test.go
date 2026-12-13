package integration_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/services/data"
)

// Drop only the acknowledgement, after the real Data prepare has completed.
type mappedFulltextReceiptTransport struct {
	http.RoundTripper
	losePrepare atomic.Bool
}

func (f *mappedFulltextReceiptTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := f.RoundTripper.RoundTrip(r)
	if err == nil && response.StatusCode == 200 && r.URL.Path == "/internal/publications/prepare" && f.losePrepare.CompareAndSwap(true, false) {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return nil, errors.New("fixture lost committed mapped fulltext prepare acknowledgement")
	}
	return response, err
}

func verifyMappedForwardFulltext(t *testing.T, ctx context.Context, cfg data.Config, metadataDB *sql.DB, faults *mappedFulltextReceiptTransport,
	admin, foreign *publicSecurityHTTP, meta, base, tenant, password string, input c.DataSourceInput, sourceDSN string,
	login func(string, string) *publicSecurityHTTP, publish func(c.Definition) c.CurrentDefinition) {
	t.Helper()
	input.Name, input.TenantIsolation = "正向全文隔离来源", "column"
	var source c.DataSource
	admin.request("POST", base+"/data/sources", input, nil, 201, &source)
	db, err := sql.Open("mysql", sourceDSN)
	if err != nil {
		t.Fatal("open isolated forward fulltext source")
	}
	table := "http_forward_ft_" + strings.ReplaceAll(c.NewID(), "-", "")[:16]
	t.Cleanup(func() {
		defer db.Close()
		_, _ = db.Exec("DROP TABLE IF EXISTS " + table)
		for _, name := range []string{"af_source_write_receipts", "af_source_write_outbox", "af_source_write_gates", "af_source_write_shared_owners", "af_source_write_identity"} {
			if _, err := db.Exec("DELETE FROM "+name+" WHERE tenant_id=?", tenant); err != nil {
				t.Error("cleanup isolated forward fulltext source controls", err)
			}
		}
	})
	title, body, secret := c.NewID(), c.NewID(), c.NewID()
	model := publish(c.Definition{Kind: c.KindSchema, Name: "正向全文笔记", Schema: &c.Schema{Mode: "schema_2_db", StorageLayout: "single",
		StorageBinding: &c.StorageBinding{DataSourceID: source.ID, Table: table, IDColumn: "id", TenantColumn: "tenant_id"}, Properties: []c.Property{
			{ID: title, Name: "标题", DataType: "string", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "title"}},
			{ID: body, Name: "正文", DataType: "text", Required: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "body"}},
			{ID: secret, Name: "内部正文", DataType: "text", Nullable: true, Mapping: &c.PropertyMapping{DataSourceID: source.ID, Column: "secret"}},
		}, Indexes: []c.Index{{ID: c.NewID(), Name: "正文全文", Type: "fulltext", FieldIDs: []string{body}}, {ID: c.NewID(), Name: "内部全文", Type: "fulltext", FieldIDs: []string{secret}}}}})
	if err := data.InitializeMappedWrites(ctx, cfg, tenant, model.Definition.ID); err != nil {
		t.Fatal(err)
	}
	instances := base + "/data/schemas/" + model.Definition.ID + "/instances"
	makeWrite := func(name, text, internal string) c.WriteRequest {
		return c.WriteRequest{IdempotencyKey: c.NewID(), Values: map[string]json.RawMessage{title: raw(name), body: raw(text), secret: raw(internal)}}
	}
	write := makeWrite("公开", "知识图谱 the ontology", "")
	var first, hidden c.Instance
	admin.request("POST", instances, write, nil, 201, &first)
	admin.request("POST", instances, makeWrite("隐藏", "知识图谱隐藏", ""), nil, 201, &hidden)
	admin.request("POST", instances, makeWrite("私有字段命中", "普通内容", "知识图谱"), nil, 201, nil)
	if _, err := db.Exec("INSERT INTO "+table+" (tenant_id,id,title,body,secret) VALUES (?,?,?,'知识图谱','')", tenant+"-foreign", c.NewID(), "foreign"); err != nil {
		t.Fatal(err)
	}
	search := c.SearchRequest{Text: "the ontology", SchemaIDs: []string{model.Definition.ID}, Limit: 10}
	var result c.SearchResult
	admin.request("POST", base+"/data/search", search, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].ID != first.ID {
		t.Fatal("controlled forward DDL did not index English stopwords")
	}
	var role c.Role
	admin.request("POST", meta+"/metadata/admin/roles", c.RoleInput{Name: "正向全文读者"}, nil, 201, &role)
	admin.request("POST", meta+"/metadata/admin/users", c.UserInput{Username: "forward-fulltext-reader", DisplayName: "正向全文读者", Enabled: true, Password: password, RoleIDs: []string{role.ID}}, nil, 201, nil)
	var policy c.PolicyRecord
	admin.request("GET", meta+"/metadata/admin/policy", nil, nil, 200, &policy)
	policy.Current.Rules = append(policy.Current.Rules, c.PermissionRule{ID: c.NewID(), RoleID: role.ID, Effect: "allow", Operation: "instance.query", ResourceID: model.Definition.ID,
		ReadFields: []string{title, body}, RowFilter: &c.Expression{Op: "ne", Field: title, Value: raw("隐藏")}})
	save := func() {
		headers := admin.request("PUT", meta+"/metadata/admin/policy", policy.Current, map[string]string{"If-Match": strconv.Quote(policy.ETag)}, 200, &policy)
		admin.request("POST", meta+"/metadata/admin/policy/publish", nil, map[string]string{"If-Match": headers.Get("ETag")}, 200, &policy)
	}
	save()
	reader := login(tenant, "forward-fulltext-reader")
	reader.t = t
	search.Text = "知识图谱"
	reader.request("POST", base+"/data/search", search, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].ID != first.ID || len(result.Data[0].Fields) != 1 || result.Data[0].Fields[0].FieldID != body {
		t.Fatal("forward fulltext bypassed current row/column or source tenant restrictions")
	}
	foreign.request("POST", base+"/data/search", search, nil, 404, nil)
	// Append a real third index; both acknowledgement loss and the subsequent
	// Metadata transaction failure must retain the same operation and source gate.
	path := meta + "/metadata/definitions/" + model.Definition.ID
	next := model.Definition
	next.Schema.Indexes = append(next.Schema.Indexes, c.Index{ID: c.NewID(), Name: "标题全文", Type: "fulltext", FieldIDs: []string{title}})
	draft := admin.request("PUT", path+"/draft", next, map[string]string{"If-Match": strconv.Quote(model.ETag)}, 200, nil)
	match := map[string]string{"If-Match": draft.Get("ETag")}
	// A matching target index created outside this operation is still drift.
	// In particular its stopword construction settings are not proven by the
	// name, columns and ngram parser alone. Neither preview nor publish may
	// bless it by switching the source catalog signature.
	indexID, _ := json.Marshal(next.Schema.Indexes[len(next.Schema.Indexes)-1].ID)
	indexName := "ix_" + fmt.Sprintf("%x", sha256.Sum256(indexID))[:32]
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var stopwords bool
	if err := conn.QueryRowContext(ctx, "SELECT @@SESSION.innodb_ft_enable_stopword").Scan(&stopwords); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "SET SESSION innodb_ft_enable_stopword=ON"); err != nil {
		t.Fatal(err)
	}
	_, createErr := conn.ExecContext(ctx, "CREATE FULLTEXT INDEX "+indexName+" ON "+table+" (title) WITH PARSER ngram")
	_, restoreErr := conn.ExecContext(ctx, "SET SESSION innodb_ft_enable_stopword=?", stopwords)
	_ = conn.Close()
	if createErr != nil || restoreErr != nil {
		t.Fatal("prepare external exact-target drift fixture")
	}
	var beforeGate, afterGate string
	if err := db.QueryRow("SELECT CONCAT(definition_digest,':',status,':',operation_id,':',catalog_signature) FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", tenant, model.Definition.ID).Scan(&beforeGate); err != nil {
		t.Fatal(err)
	}
	admin.request("POST", path+"/preview", nil, match, 422, nil)
	admin.request("POST", path+"/publish", nil, match, 422, nil)
	if err := db.QueryRow("SELECT CONCAT(definition_digest,':',status,':',operation_id,':',catalog_signature) FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", tenant, model.Definition.ID).Scan(&afterGate); err != nil || afterGate != beforeGate {
		t.Fatal("rejected public publication changed source admission evidence")
	}
	var unchanged c.CurrentDefinition
	admin.request("GET", path, nil, nil, 200, &unchanged)
	if unchanged.ETag != model.ETag {
		t.Fatal("rejected external index became a current definition")
	}
	// Only remove the explicitly created test drift, never product recovery DDL.
	if _, err := db.Exec("DROP INDEX " + indexName + " ON " + table); err != nil {
		t.Fatal(err)
	}
	var preview c.PrepareResult
	admin.request("POST", path+"/preview", nil, match, 200, &preview)
	if len(preview.Statements) != 1 || !strings.HasPrefix(preview.Statements[0], "CREATE FULLTEXT INDEX") || !strings.HasSuffix(preview.Statements[0], "WITH PARSER ngram") {
		t.Fatal("public forward preview did not return exact fulltext plan")
	}
	faults.losePrepare.Store(true)
	admin.request("POST", path+"/publish", nil, match, 503, nil)
	var operation, sourceGate, signature string
	if err := cfg.Engine.DB().QueryRow("SELECT operation_id FROM af_data_gates WHERE tenant_id=? AND definition_id=? AND status='prepared'", tenant, model.Definition.ID).Scan(&operation); err != nil {
		t.Fatal("lost acknowledgement did not retain prepared Data evidence", err)
	}
	if err := db.QueryRow("SELECT status FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", tenant, model.Definition.ID).Scan(&sourceGate); err != nil || sourceGate != "blocked" {
		t.Fatal("lost acknowledgement reopened source writes")
	}
	admin.request("POST", base+"/data/search", search, nil, 422, nil)
	admin.request("POST", instances, makeWrite("blocked", "blocked", ""), nil, 422, nil)
	var tableName, shape string
	if err := db.QueryRow("SHOW CREATE TABLE "+table).Scan(&tableName, &shape); err != nil || strings.Count(shape, "FULLTEXT KEY") != 3 {
		t.Fatal("prepare acknowledgement was lost before actual index DDL", err)
	}
	trigger := "forward_ft_audit_" + strings.ReplaceAll(c.NewID(), "-", "")[:16]
	if _, err := metadataDB.Exec("CREATE TRIGGER " + trigger + " BEFORE INSERT ON af_meta_outbox FOR EACH ROW BEGIN IF NEW.object_id='" + model.Definition.ID + "' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture forward fulltext audit unavailable'; END IF; END"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = metadataDB.Exec("DROP TRIGGER IF EXISTS " + trigger) })
	admin.request("POST", path+"/publish", nil, match, 500, nil)
	var old c.CurrentDefinition
	admin.request("GET", path, nil, nil, 200, &old)
	if old.ETag != model.ETag {
		t.Fatal("failed Metadata audit changed the current definition")
	}
	if _, err := metadataDB.Exec("DROP TRIGGER " + trigger); err != nil {
		t.Fatal(err)
	}
	var publication c.Publication
	admin.request("POST", path+"/publish", nil, match, 200, &publication)
	if publication.ID != operation || publication.Status != "succeeded" {
		t.Fatal("forward fulltext retry did not recover the original publication")
	}
	var afterShape string
	if err := db.QueryRow("SHOW CREATE TABLE "+table).Scan(&tableName, &afterShape); err != nil || afterShape != shape {
		t.Fatal("forward fulltext recovery changed completed physical indexes")
	}
	var catalog c.SourceTable
	admin.request("GET", base+"/data/sources/"+source.ID+"/tables/"+table, nil, nil, 200, &catalog)
	if err := db.QueryRow("SELECT status,catalog_signature FROM af_source_write_gates WHERE tenant_id=? AND schema_id=?", tenant, model.Definition.ID).Scan(&sourceGate, &signature); err != nil || sourceGate != "ready" || signature != catalog.Signature {
		t.Fatal("source gate did not bind the activated physical index catalog")
	}
	var replay c.Instance
	admin.request("POST", instances, write, nil, 200, &replay)
	if replay.ID != first.ID || replay.ETag != first.ETag {
		t.Fatal("fulltext publication changed an existing write receipt or row ETag")
	}
	var receiptCount, eventCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM af_source_write_receipts WHERE tenant_id=? AND schema_id=? AND request_key=?", tenant, model.Definition.ID, write.IdempotencyKey).Scan(&receiptCount); err != nil || receiptCount != 1 {
		t.Fatal("fulltext recovery duplicated the original receipt")
	}
	if err := metadataDB.QueryRow("SELECT COUNT(*) FROM af_meta_outbox WHERE tenant_id=? AND id=?", tenant, operation).Scan(&eventCount); err != nil || eventCount != 1 {
		t.Fatal("fulltext recovery did not persist one Metadata audit event")
	}
	// Current source row ETags bind the definition digest. A receipt replay
	// retains its original response, while a new write uses the current read.
	admin.request("GET", instances+"/"+first.ID, nil, nil, 200, &replay)
	admin.request("PATCH", instances+"/"+first.ID, c.WriteRequest{Values: map[string]json.RawMessage{body: raw("关系数据库")}}, map[string]string{"If-Match": strconv.Quote(replay.ETag)}, 200, &replay)
	search.Text = "the ontology"
	reader.request("POST", base+"/data/search", search, nil, 200, &result)
	if len(result.Data) != 0 {
		t.Fatal("forward fulltext retained stale content after update")
	}
	search.Text = "关系数据库"
	reader.request("POST", base+"/data/search", search, nil, 200, &result)
	if len(result.Data) != 1 || result.Data[0].ID != first.ID {
		t.Fatal("forward fulltext missed updated content")
	}
	admin.request("DELETE", instances+"/"+first.ID, nil, map[string]string{"If-Match": strconv.Quote(replay.ETag)}, 204, nil)
	reader.request("POST", base+"/data/search", search, nil, 200, &result)
	if len(result.Data) != 0 {
		t.Fatal("forward fulltext retained deleted content")
	}
	policy.Current.Rules[len(policy.Current.Rules)-1].Effect = "deny"
	policy.Current.Rules[len(policy.Current.Rules)-1].ReadFields = nil
	policy.Current.Rules[len(policy.Current.Rules)-1].RowFilter = nil
	save()
	reader.request("POST", base+"/data/search", search, nil, 403, nil)
}
