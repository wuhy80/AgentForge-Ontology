package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLSharedWriteTenantIsolation(t *testing.T) {
	a := mappedWriteFixtureFor(t, "column", "")
	table := a.current.Definition.Schema.StorageBinding.Table
	b := mappedWriteFixtureFor(t, "column", table)
	for _, f := range []*mappedWriteFixture{a, b} {
		if err := InitializeMappedWrites(f.ctx, f.cfg, f.source.TenantID, f.current.Definition.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Both tenants use the same business key, receipt key and actor. A denied
	// field in one tenant must not be authorized by the other tenant's receipt.
	rowKey := "shared-row"
	var instances []c.Instance
	for i, f := range []*mappedWriteFixture{a, b} {
		auth := f.cfg.Authorizer
		if i == 1 {
			f.cfg.Authorizer = authorizerFunc(func(ctx context.Context, p c.Principal, r c.AuthorizationRequest) (c.Decision, error) {
				d, err := auth.Authorize(ctx, p, r)
				d.WriteFields = []string{f.code, f.amount}
				return d, err
			})
			f.app = NewHandler(f.cfg)
		}
		request := c.WriteRequest{Values: f.values(rowKey, "10"), IdempotencyKey: rowKey}
		if i == 1 {
			f.requireStatus(f.request("POST", f.base(), request, ""), 403)
			delete(request.Values, f.hidden)
		}
		created := f.request("POST", f.base(), request, "")
		f.requireStatus(created, 201)
		f.requireStatus(f.request("POST", f.base(), request, ""), 200)
		var item c.Instance
		if err := json.Unmarshal(created.Body.Bytes(), &item); err != nil {
			t.Fatal(err)
		}
		instances = append(instances, item)
	}
	// Imported business databases can reuse the same physical UUID in each
	// partition. Lookup, update and delete must constrain both components.
	if _, err := a.db.Exec("UPDATE "+quote(table)+" SET id=? WHERE tenant_id=? AND id=?", instances[0].ID, b.source.TenantID, instances[1].ID); err != nil {
		t.Fatal(err)
	}
	update := c.WriteRequest{Values: map[string]json.RawMessage{a.amount: json.RawMessage(`"15"`)}}
	patched := a.request("PATCH", a.base()+"/"+instances[0].ID, update, instances[0].ETag)
	a.requireStatus(patched, 200)
	var latest c.Instance
	if err := json.Unmarshal(patched.Body.Bytes(), &latest); err != nil {
		t.Fatal(err)
	}
	a.requireStatus(a.request("DELETE", a.base()+"/"+latest.ID, nil, latest.ETag), 204)
	kept := b.request("GET", b.base()+"/"+latest.ID, nil, "")
	b.requireStatus(kept, 200)
	if err := json.Unmarshal(kept.Body.Bytes(), &latest); err != nil || string(latest.Values[b.amount]) != `"10.0000"` {
		t.Fatalf("other tenant's row changed: %v", err)
	}
	// Reconcile a chunk from each tenant with identical operation and key.
	for _, f := range []*mappedWriteFixture{a, b} {
		p := c.Principal{TenantID: f.source.TenantID, Subject: "same-importer"}
		target, err := f.h.mappedCSVTarget(f.ctx, f.current)
		if err != nil {
			t.Fatal(err)
		}
		chunk := mappedCSVChunk{target: *target, schema: f.current.Definition.ID, etag: f.current.ETag, key: "same-import"}
		chunk.rows = []c.TransactionOperation{{ClientKey: "1", Operation: "create", SchemaID: chunk.schema, SchemaETag: chunk.etag, Values: f.values("csv-key", "3")}}
		chunk.hash = digest(chunk.rows)
		committed, err := f.h.mappedCSVCommitted(f.ctx, p, *target, chunk.schema, chunk.key, chunk.hash)
		if err != nil || committed {
			t.Fatalf("unexpected initial receipt: %v %v", committed, err)
		}
		for range 2 {
			err = f.cfg.Engine.WithTx(f.ctx, func(tx *sql.Tx) error {
				return f.h.writeMappedCSVChunk(f.ctx, tx, p, chunk, func() error { return nil }, func() error { return nil })
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if ok, err := f.h.mappedCSVCommitted(f.ctx, p, *target, chunk.schema, chunk.key, chunk.hash); err != nil || !ok {
			t.Fatalf("missing receipt: %v", err)
		}
	}
	var rows int
	if err := a.db.QueryRow("SELECT COUNT(*) FROM " + quote(table) + " WHERE code='csv-key'").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("duplicate or missing import rows: %d %v", rows, err)
	}
	if _, err := a.db.Exec("CREATE UNIQUE INDEX unsafe_prefix ON " + quote(table) + " (tenant_id(1),id,code)"); err != nil {
		t.Fatal(err)
	}
	if err := InitializeMappedWrites(a.ctx, a.cfg, a.source.TenantID, a.current.Definition.ID); err == nil || !strings.Contains(err.Error(), "mapped_write_partition_unsupported") {
		t.Fatalf("partial tenant index accepted: %v", err)
	}
}
