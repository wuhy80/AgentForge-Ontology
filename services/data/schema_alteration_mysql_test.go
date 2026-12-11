package data

import (
	"encoding/json"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLPlatformAlterationRecovery(t *testing.T) {
	f := newPlatformMigrationFixture(t)
	row, _ := f.create("A", "before-alter")
	current := cloneMigrationDefinition(f.d)
	current.Schema.Properties[2].Deprecated = true
	current.Schema.Indexes = []c.Index{{ID: c.NewID(), Name: "编码索引", FieldIDs: []string{testFieldCode}}}
	req := c.PrepareRequest{OperationID: c.NewID(), Definition: current, PreviousDigest: digest(f.d), Digest: digest(current)}
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 200)
	f.activate(req)
	next := cloneMigrationDefinition(current)
	next.Schema.Properties = next.Schema.Properties[:2]
	next.Schema.Properties[0].DataType = "text"
	next.Schema.Properties[1].Precision = 30
	next.Schema.Indexes[0].FieldIDs = []string{testFieldPrice}
	next.Schema.DroppedFieldIDs = []string{testFieldDept}
	req = c.PrepareRequest{OperationID: c.NewID(), Definition: next, PreviousDigest: digest(current), Digest: digest(next)}
	preview := f.call("POST", "/internal/publications/preview", req, "")
	f.expect(preview, 200)
	var result c.PrepareResult
	if err := json.Unmarshal(preview.Body.Bytes(), &result); err != nil || len(result.Statements) != 2 || !strings.Contains(result.Statements[0], "DROP COLUMN") || !strings.Contains(result.Statements[0], "DROP INDEX") {
		t.Fatalf("unexpected alteration preview: %s", preview.Body)
	}
	// Simulate loss after the atomic ALTER commits, but before the ETag
	// transaction finishes. A resumed job must recognize the exact target.
	trigger := quote(physical("test_fail_", c.NewID()))
	db := f.engine.DB()
	table := quote(tableName(f.d.ID))
	if _, err := db.ExecContext(f.ctx, "CREATE TRIGGER "+trigger+" BEFORE UPDATE ON "+table+" FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='isolated fixture'"); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(f.ctx, "DROP TRIGGER IF EXISTS "+trigger)
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 503)
	if err := verifyTable(f.ctx, db, next); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(f.ctx, "DROP TRIGGER "+trigger); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(f.ctx, "ALTER TABLE "+table+" ADD COLUMN stray INT"); err != nil {
		t.Fatal(err)
	}
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 503)
	if _, err := db.ExecContext(f.ctx, "ALTER TABLE "+table+" DROP COLUMN stray"); err != nil {
		t.Fatal(err)
	}
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 200)
	f.activate(req)
	path := "/data/schemas/" + f.d.ID + "/instances/" + row.ID
	read := func() c.Instance {
		t.Helper()
		response := f.call("GET", path, nil, "")
		f.expect(response, 200)
		var got c.Instance
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	after := read()
	if after.ETag == row.ETag || after.ID != row.ID || len(after.Values) != 2 || string(after.Values[testFieldPrice]) != string(row.Values[testFieldPrice]) || string(after.Values[testFieldCode]) != string(row.Values[testFieldCode]) {
		t.Fatal("alteration lost retained values or failed to rotate concurrency token")
	}
	f.expect(f.call("POST", "/internal/publications/prepare", req, ""), 200)
	if read().ETag != after.ETag {
		t.Fatal("replay rotated ETag twice")
	}
}
