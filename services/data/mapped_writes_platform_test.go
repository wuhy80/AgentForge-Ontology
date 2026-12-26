package data

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLPlatformMappedWrites(t *testing.T) {
	// Dedicated databases have one source owner. Run the cases serially,
	// including when the same source DSNs are used by MySQL platform tests.
	for _, driver := range []string{"mysql", "postgresql"} {
		for _, isolation := range []string{"dedicated", "column"} {
			t.Run(driver+"/"+isolation, func(t *testing.T) {
				a := newMappedWritePlatformFixture(t, "postgresql", driver, isolation, "")
				a.rejectUnsupportedMappedPreviews()
				a.publishMappedWriteHTTP()
				first := a.createMappedWriteRow("9007199254740993.1234")
				if isolation == "dedicated" {
					a.updateAndDeleteMappedRow(first)
					a.checkMappedBulk()
					a.bindDedicatedReverseTable()
					a.publishMappedWriteHTTP()
					a.updateAndDeleteMappedRow(a.createMappedWriteRow("9007199254740994.2345"))
					return
				}

				table := a.current.Definition.Schema.StorageBinding.Table
				b := newMappedWritePlatformFixture(t, "postgresql", driver, isolation, table)
				b.publishMappedWriteHTTP()
				second := b.createMappedWriteRow("9007199254740994.2345")
				foreign := b.base() + "/" + first.ID
				b.requireStatus(b.request("GET", foreign, nil, ""), 404)
				b.requireStatus(b.request("PATCH", foreign, c.WriteRequest{Values: b.values("same-key", "1")}, first.ETag), 404)
				b.requireStatus(b.request("DELETE", foreign, nil, first.ETag), 404)

				// Imported rows may also have identical physical UUIDs. Force
				// the collision, then use the fresh ETag for the second row.
				name, err := sourceQuote(driver, table)
				if err != nil {
					t.Fatal(err)
				}
				stmt := sourceBind(driver, "UPDATE "+name+" SET id=? WHERE tenant_id=? AND id=?")
				if _, err := b.db.ExecContext(b.ctx, stmt, first.ID, b.source.TenantID, second.ID); err != nil {
					t.Fatal("could not reuse a physical UUID in the other partition")
				}
				other := b.readMappedWriteRow(first.ID)
				if other.ETag == first.ETag || string(other.Values[b.amount]) != string(second.Values[b.amount]) {
					t.Fatal("shared read did not distinguish tenant partitions")
				}
				b.requireStatus(b.request("DELETE", foreign, nil, first.ETag), 412)
				a.updateAndDeleteMappedRow(first)
				kept := b.readMappedWriteRow(first.ID)
				if kept.ETag != other.ETag || string(kept.Values[b.amount]) != string(other.Values[b.amount]) {
					t.Fatal("update or delete affected the other partition")
				}
				b.updateAndDeleteMappedRow(kept)
				b.checkMappedBulk()
			})
		}
	}
}

func (f *mappedWriteFixture) rejectUnsupportedMappedPreviews() {
	f.t.Helper()
	reject := func(kind string, d c.Definition) {
		f.t.Helper()
		w := f.request("POST", "/internal/publications/preview", c.PrepareRequest{Definition: d}, "")
		if w.Code != 422 || mutationDecode[c.Error](f.t, w).Code == "" {
			f.t.Fatalf("expected explicit rejection of %s on PostgreSQL platform, got HTTP %d", kind, w.Code)
		}
	}
	split := cloneMigrationDefinition(f.current.Definition)
	m := split.Schema.Properties[2].Mapping
	m.Table, m.KeyColumn, m.TenantColumn = "extra_"+strings.ReplaceAll(c.NewID(), "-", ""), "", split.Schema.StorageBinding.TenantColumn
	reject("missing association key", split)
	fulltext := cloneMigrationDefinition(f.current.Definition)
	forwardFulltextDefinition(&fulltext)
	if f.source.Driver == "mysql" {
		w := f.request("POST", "/internal/publications/preview", c.PrepareRequest{Definition: fulltext}, "")
		f.requireStatus(w, 200)
		if !strings.Contains(w.Body.String(), "WITH PARSER ngram") {
			f.t.Fatal("missing MySQL ngram DDL on PostgreSQL platform")
		}
	} else {
		reject("fulltext mapping on a non-MySQL source", fulltext)
	}
	forwardFulltextDefinition(&split)
	reject("multi-table fulltext mapping", split)
	reject("foreign key with wrong cardinality", c.Definition{ID: c.NewID(), TenantID: f.source.TenantID, Kind: c.KindLink, Name: "外部关联",
		Link: &c.Link{SourceSchemaID: f.current.Definition.ID, TargetSchemaID: c.NewID(), Cardinality: "N:M", OnDelete: "restrict",
			ForwardName: "归属", ReverseName: "包含", StorageBinding: &c.LinkStorageBinding{
				Mode: "foreign_key", DataSourceID: f.source.ID, ForeignKeySide: "source", ForeignKeyColumn: "parent_id"}}})
}

// Reuse the dedicated registration and create an independent existing table
// with compatible columns and indexes. Only fixture setup may issue this DDL.
func (f *mappedWriteFixture) bindDedicatedReverseTable() {
	f.t.Helper()
	driver := f.source.Driver
	existing := "reverse_" + strings.ReplaceAll(c.NewID(), "-", "")
	from, err := sourceQuote(driver, f.current.Definition.Schema.StorageBinding.Table)
	if err != nil {
		f.t.Fatal(err)
	}
	to, err := sourceQuote(driver, existing)
	if err != nil {
		f.t.Fatal(err)
	}
	ddl := "CREATE TABLE " + to + " LIKE " + from
	if driver == "postgresql" {
		ddl = "CREATE TABLE " + to + " (LIKE " + from + " INCLUDING INDEXES)"
	}
	if _, err := f.db.ExecContext(f.ctx, ddl); err != nil {
		f.t.Fatal("could not create isolated reverse mapping table")
	}
	f.t.Cleanup(func() {
		if _, err := f.db.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+to); err != nil {
			f.t.Error("could not clean up isolated reverse mapping table")
		}
	})
	f.setMappedWriteDefinition(existing)
}

func (f *mappedWriteFixture) publishMappedWriteHTTP() {
	f.t.Helper()
	d := f.current.Definition
	req := c.PrepareRequest{Definition: d, Digest: f.current.ETag, OperationID: c.NewID()}
	activate := c.ActivateRequest{DefinitionID: d.ID, Digest: req.Digest, OperationID: req.OperationID}
	post := func(phase string, body any, want string) c.PrepareResult {
		f.t.Helper()
		w := f.request("POST", "/internal/publications/"+phase, body, "")
		f.requireStatus(w, 200)
		result := mutationDecode[c.PrepareResult](f.t, w)
		if result.OperationID != req.OperationID || result.Status != want {
			f.t.Fatalf("mapped %s did not return the expected operation and %s status", phase, want)
		}
		return result
	}
	signature := func() string {
		f.t.Helper()
		b := d.Schema.StorageBinding
		catalog, err := readSourceTable(f.ctx, f.db, f.source, b.Namespace, b.Table)
		var missing *apiError
		if errors.As(err, &missing) && missing.code == "source_table_not_found" {
			return ""
		}
		if err != nil || catalog.Signature == "" {
			f.t.Fatal("could not inspect mapped source catalog")
		}
		return catalog.Signature
	}
	forward := d.Schema.Mode == "schema_2_db"
	before := signature()
	preview := post("preview", req, "preview")
	if (before == "") != forward || (len(preview.Statements) > 0) != forward || signature() != before {
		f.t.Fatal("preview did not preserve the source or planned DDL in the wrong direction")
	}
	db := f.cfg.Engine.DB()
	var gates int
	if err := db.QueryRowContext(f.ctx, "SELECT count(*) FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2", d.TenantID, d.ID).Scan(&gates); err != nil || gates != 0 {
		f.t.Fatal("preview must leave the PostgreSQL platform gate absent")
	}
	prepared := post("prepare", req, "prepared")
	if !slices.Equal(preview.Statements, prepared.Statements) {
		f.t.Fatal("prepare changed the previewed source DDL")
	}
	wrong := activate
	wrong.OperationID = c.NewID()
	f.requireStatus(f.request("POST", "/internal/publications/activate", wrong, ""), 409)
	post("activate", activate, "ready")
	if len(post("prepare", req, "ready").Statements) != 0 {
		f.t.Fatal("ready replay issued source DDL")
	}
	after := signature()
	if after == "" || !forward && after != before {
		f.t.Fatal("publication lost the source table or changed a reverse mapping")
	}
	const check = `SELECT
		(SELECT count(*) FROM public.af_data_gates WHERE tenant_id=$1 AND definition_id=$2 AND operation_id=$3 AND digest=$4 AND status='ready'),
		(SELECT count(*) FROM public.af_data_mapped_steps WHERE tenant_id=$1 AND definition_id=$2 AND operation_id=$3 AND status='prepared'),
		(SELECT count(*) FROM public.af_data_mapped_targets WHERE tenant_id=$1 AND definition_id=$2)`
	var steps, targets int
	if err := db.QueryRowContext(f.ctx, check, d.TenantID, d.ID, req.OperationID, req.Digest).Scan(&gates, &steps, &targets); err != nil ||
		gates != 1 || steps != 1 || forward && targets != 1 || !forward && targets != 0 {
		f.t.Fatal("incorrect PostgreSQL platform gate, publication step or forward target reservation")
	}
}

func (f *mappedWriteFixture) checkMappedCapabilities(allowed bool, reason string) {
	f.t.Helper()
	w := f.request("GET", "/data/schemas/"+f.current.Definition.ID+"/write-capabilities", nil, "")
	f.requireStatus(w, 200)
	capabilities := mutationDecode[c.WriteCapabilities](f.t, w)
	if len(capabilities.Operations) != 8 {
		f.t.Fatal("missing mapped operation capabilities")
	}
	for _, op := range capabilities.Operations {
		if op.Allowed != allowed || op.Reason != reason {
			f.t.Fatalf("unexpected mapped capability %s allowed=%t reason=%s", op.Name, op.Allowed, op.Reason)
		}
	}
}

func (f *mappedWriteFixture) createMappedWriteRow(amount string) c.Instance {
	f.t.Helper()
	f.checkMappedCapabilities(false, "mapped_write_not_initialized")
	request := c.WriteRequest{Values: f.values("same-key", amount), IdempotencyKey: "same-create"}
	f.requireStatus(f.request("POST", f.base(), request, ""), 422)
	if ready, reason, err := f.h.mappedMutationReadiness(f.ctx, f.current); err != nil || ready || reason != "mapped_write_not_initialized" {
		f.t.Fatalf("expected a valid mapping awaiting explicit initialization, got %q", reason)
	}
	for range 2 {
		if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
			f.t.Fatalf("explicit source initialization failed: %v", err)
		}
	}
	// Exercise a bound candidate-row predicate on both source drivers. The
	// failed attempt must leave the same idempotency key available.
	f.checkMappedCapabilities(true, "")
	f.cfg.Authorizer = authorizerFunc(func(_ context.Context, _ c.Principal, req c.AuthorizationRequest) (c.Decision, error) {
		d := c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "mapped-row-policy"}
		if req.Operation == "instance.create" || req.Operation == "instance.patch" {
			d.NewRowFilter = &c.Expression{Op: "eq", Field: f.code, Value: raw("same-key")}
		}
		return d, nil
	})
	f.app = NewHandler(f.cfg)
	denied := c.WriteRequest{Values: f.values("different-key", amount), IdempotencyKey: request.IdempotencyKey}
	f.requireStatus(f.request("POST", f.base(), denied, ""), 403)
	created := f.request("POST", f.base(), request, "")
	f.requireStatus(created, 201)
	row := mutationDecode[c.Instance](f.t, created)
	if !uuidPattern.MatchString(row.ID) || row.SchemaID != f.current.Definition.ID || len(row.ETag) != 64 ||
		string(row.Values[f.amount]) != strconvQuote(amount) || created.Header().Get("ETag") != strconvQuote(row.ETag) {
		f.t.Fatal("create lost the mapped identity, decimal precision or strong ETag")
	}
	replay := f.request("POST", f.base(), request, "")
	f.requireStatus(replay, 200)
	if again := mutationDecode[c.Instance](f.t, replay); again.ID != row.ID || again.ETag != row.ETag {
		f.t.Fatal("mapped create replay changed the original receipt")
	}
	changed := c.WriteRequest{Values: f.values("same-key", "1"), IdempotencyKey: request.IdempotencyKey}
	conflict := f.request("POST", f.base(), changed, "")
	f.requireStatus(conflict, 409)
	if mutationDecode[c.Error](f.t, conflict).Code != "idempotency_conflict" {
		f.t.Fatal("changed intent was not rejected by the source receipt")
	}
	request.IdempotencyKey = "duplicate-code"
	duplicate := f.request("POST", f.base(), request, "")
	f.requireStatus(duplicate, 409)
	if mutationDecode[c.Error](f.t, duplicate).Code != "constraint_conflict" {
		f.t.Fatal("source unique key violation was not translated to a constraint conflict")
	}
	return row
}

func (f *mappedWriteFixture) readMappedWriteRow(id string) c.Instance {
	f.t.Helper()
	w := f.request("GET", f.base()+"/"+id, nil, "")
	f.requireStatus(w, 200)
	row := mutationDecode[c.Instance](f.t, w)
	if row.ID != id || len(row.ETag) != 64 || w.Header().Get("ETag") != strconvQuote(row.ETag) {
		f.t.Fatal("mapped read lost the row identity or strong ETag")
	}
	return row
}

func (f *mappedWriteFixture) updateAndDeleteMappedRow(row c.Instance) {
	f.t.Helper()
	query := c.QuerySpec{From: c.Source{SchemaID: row.SchemaID}, Select: []string{f.amount}, Page: c.Page{Limit: 10}}
	w := f.request("POST", "/data/query", query, "")
	f.requireStatus(w, 200)
	result := mutationDecode[c.QueryResult](f.t, w)
	if len(result.Data) != 1 || result.HasMore || result.Data[0].ID != row.ID || result.Data[0].ETag != row.ETag ||
		len(result.Data[0].Values) != 1 || string(result.Data[0].Values[f.amount]) != string(row.Values[f.amount]) {
		f.t.Fatal("source projection returned the wrong partition, fields or complete-row ETag")
	}
	path := f.base() + "/" + row.ID
	patch := c.WriteRequest{Values: map[string]json.RawMessage{f.amount: raw("9007199254740995.1")}}
	updated := f.request("PATCH", path, patch, row.ETag)
	f.requireStatus(updated, 200)
	next := mutationDecode[c.Instance](f.t, updated)
	stored := f.readMappedWriteRow(row.ID)
	if next.ID != row.ID || next.ETag == row.ETag || next.ETag != stored.ETag || string(stored.Values[f.amount]) != `"9007199254740995.1000"` {
		f.t.Fatal("PATCH did not persist the decimal and the new complete-row ETag")
	}
	f.requireStatus(f.request("PATCH", path, patch, row.ETag), 412)

	// Repeating the unique key in values exercises the comparison dialect,
	// and the same business key can exist in another tenant's partition.
	upsert := c.UpsertRequest{
		Match:  c.WriteMatch{IndexID: f.current.Definition.Schema.Indexes[0].ID, Values: map[string]json.RawMessage{f.code: raw("same-key")}},
		Values: f.values("same-key", "7"), IdempotencyKey: "same-upsert",
	}
	w = f.request("POST", f.base()+"/upsert", upsert, next.ETag)
	f.requireStatus(w, 200)
	resultRow := mutationDecode[c.WriteResult](f.t, w)
	if resultRow.Outcome != "updated" || resultRow.ID != row.ID || resultRow.ETag == next.ETag || string(resultRow.Values[f.amount]) != `"7.0000"` {
		f.t.Fatal("source unique-key upsert did not update the expected row")
	}
	f.requireStatus(f.request("DELETE", path, nil, next.ETag), 412)
	f.requireStatus(f.request("DELETE", path, nil, resultRow.ETag), 204)
	f.requireStatus(f.request("GET", path, nil, ""), 404)

	// Only the source transaction owns receipts and events, even when both
	// databases are PostgreSQL. PATCH and DELETE do not take receipt keys.
	for _, check := range []struct {
		table string
		want  int
	}{
		{"af_source_write_receipts", 2}, {"af_source_write_outbox", 4},
		{"af_data_write_receipts", 0}, {"af_data_outbox", 0},
	} {
		db := f.db
		q := "SELECT count(*) FROM " + check.table + " WHERE tenant_id=? AND schema_id=?"
		if strings.HasPrefix(check.table, "af_source_") {
			q = sourceControlSQL(f.source.Driver, q)
		} else {
			db, q = f.cfg.Engine.DB(), f.h.platformBind(q)
		}
		var got int
		if err := db.QueryRowContext(f.ctx, q, f.source.TenantID, row.SchemaID).Scan(&got); err != nil || got != check.want {
			f.t.Fatalf("unexpected count in %s: got %d, want %d, err=%v", check.table, got, check.want, err)
		}
	}
}

// A failed second row must not commit the first one or retain its receipt.
func (f *mappedWriteFixture) checkMappedBulk() {
	f.t.Helper()
	f.cfg.Authorizer = authorizerFunc(func(context.Context, c.Principal, c.AuthorizationRequest) (c.Decision, error) {
		return c.Decision{Allow: true, ReadFields: []string{"*"}, WriteFields: []string{"*"}, State: "mapped-bulk"}, nil
	})
	f.app = NewHandler(f.cfg)
	request := c.BulkWriteRequest{IdempotencyKey: c.NewID(), Items: []c.BulkWriteItem{
		{ClientKey: "a", Values: f.values("a", "1")}, {ClientKey: "b", Values: f.values("a", "2")},
	}}
	f.requireStatus(f.request("POST", f.base()+"/bulk-create", request, ""), 409)
	request.Items[1].Values = f.values("b", "2")
	call := func(op string, req c.BulkWriteRequest, replay bool) c.BulkWriteResult {
		f.t.Helper()
		w := f.request("POST", f.base()+"/bulk-"+op, req, "")
		f.requireStatus(w, 200)
		out := mutationDecode[c.BulkWriteResult](f.t, w)
		if !out.Committed || !out.Atomic || out.Replayed != replay || len(out.Results) != 2 || out.Results[0].ClientKey != "a" || out.Results[1].ClientKey != "b" {
			f.t.Fatalf("unexpected mapped bulk %s receipt", op)
		}
		return out
	}
	rows := call("create", request, false)
	replayed := call("create", request, true)
	for i, r := range rows.Results {
		if r.ID != replayed.Results[i].ID || r.ETag != replayed.Results[i].ETag {
			f.t.Fatal("bulk create replay changed ID or ETag")
		}
	}
	for _, op := range []string{"update", "upsert", "delete"} {
		req := c.BulkWriteRequest{IdempotencyKey: c.NewID()}
		for _, r := range rows.Results {
			item := c.BulkWriteItem{ClientKey: r.ClientKey, ID: r.ID, IfMatch: strconvQuote(r.ETag)}
			if op == "update" {
				item.Values = map[string]json.RawMessage{f.amount: raw("3")}
			}
			if op == "upsert" {
				item.ID = ""
				item.Match = &c.WriteMatch{ID: r.ID}
				item.Values = map[string]json.RawMessage{f.amount: raw("4")}
			}
			req.Items = append(req.Items, item)
		}
		next := call(op, req, false)
		for i, r := range next.Results {
			if r.ID != rows.Results[i].ID {
				f.t.Fatal("bulk mutation changed the row identity")
			}
			if op == "delete" {
				f.requireStatus(f.request("GET", f.base()+"/"+r.ID, nil, ""), 404)
				continue
			}
			cur := f.readMappedWriteRow(r.ID)
			want := map[string]string{"update": "3.0000", "upsert": "4.0000"}[op]
			if string(cur.Values[f.amount]) != strconvQuote(want) || cur.ETag != r.ETag || cur.ETag == rows.Results[i].ETag {
				f.t.Fatalf("bulk %s receipt differs from persisted row", op)
			}
		}
		rows = next
	}
}
