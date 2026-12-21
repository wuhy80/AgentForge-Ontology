package data

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestMySQLManagedMutationLimits(t *testing.T)      { testManagedMutationLimits(t, "mysql") }
func TestPostgreSQLManagedMutationLimits(t *testing.T) { testManagedMutationLimits(t, "postgresql") }

func testManagedMutationLimits(t *testing.T, driver string) {
	t.Run("foreign_key", func(t *testing.T) {
		f, _ := newManagedHistoryClients(t, driver, nil)
		a, b := f.create("a"), f.create("b")
		edge := pgDDLTestLink("N:M")
		edge.TenantID, edge.Link.SourceSchemaID, edge.Link.TargetSchemaID = f.d.TenantID, f.d.ID, f.d.ID
		name := quote(linkTableName(edge.ID))
		var ddl []string
		if f.postgres {
			spec, err := postgresManagedTable(edge)
			if err != nil {
				t.Fatal("invalid managed link")
			}
			ddl = spec.statements()
		} else {
			statement, err := linkDDL(edge)
			if err != nil {
				t.Fatal("invalid managed link")
			}
			ddl = []string{statement}
		}
		// Use the published layout and seed only the fixture relation directly.
		for i, statement := range ddl {
			if _, err := f.db.ExecContext(t.Context(), statement); err != nil {
				t.Fatalf("create managed link: %T", err)
			}
			if i == 0 {
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if _, err := f.db.ExecContext(ctx, managedSQL("DROP TABLE "+name, f.postgres)); err != nil {
						t.Error("drop managed link")
					}
				})
			}
		}
		stmt := "INSERT INTO " + name + " (tenant_id,id,source_id,target_id,etag) VALUES (?,?,?,?,?)"
		if _, err := f.db.ExecContext(t.Context(), managedSQL(stmt, f.postgres), edge.TenantID, c.NewID(), a.ID, b.ID, c.NewID()); err != nil {
			t.Fatalf("seed link: %T", err)
		}
		for _, row := range []c.Instance{a, b} {
			result := f.call("DELETE", "/"+row.ID, nil, strconv.Quote(row.ETag), 409)
			if mutationDecode[c.Error](t, result).Code != "link_restrict" {
				t.Fatal("missing link restriction")
			}
			if f.instance(f.call("GET", "/"+row.ID, nil, "", 200)).ETag != row.ETag {
				t.Fatal("restricted delete changed row")
			}
		}
		f.effects(2, 2, 2, 0)
	})
	t.Run("unsigned_history", func(t *testing.T) {
		f, _ := newManagedHistoryClients(t, driver, nil)
		row := f.create("limit")
		// Exercise the last representable ordinal without inserting 2^64 rows.
		stmt := "UPDATE af_data_record_history SET ordinal=18446744073709551614 WHERE " + recordHistoryScope
		if _, err := f.db.ExecContext(t.Context(), managedSQL(stmt, f.postgres), f.d.TenantID, f.d.ID, row.ID); err != nil {
			t.Fatalf("set ordinal: %T", err)
		}
		path := "/" + row.ID
		patch := c.WriteRequest{Values: map[string]json.RawMessage{testFieldDept: raw("D2")}}
		current := f.instance(f.call("PATCH", path, patch, strconv.Quote(row.ETag), 200))
		if f.count("SELECT COUNT(*) FROM af_data_record_history WHERE "+recordHistoryScope+" AND ordinal=18446744073709551615", f.d.TenantID, f.d.ID, row.ID) != 1 {
			t.Fatal("maximum ordinal not stored exactly")
		}
		page := func(cursor string) c.RecordHistoryPage {
			return mutationDecode[c.RecordHistoryPage](t, f.call("GET", path+"/history?limit=1&cursor="+url.QueryEscape(cursor), nil, "", 200))
		}
		latest := page("")
		if len(latest.Data) != 1 || latest.Data[0].Operation != c.RecordHistoryUpdate || !latest.HasMore || latest.NextCursor == "" {
			t.Fatal("maximum ordinal missing from history")
		}
		previous := page(latest.NextCursor)
		if len(previous.Data) != 1 || previous.Data[0].Operation != c.RecordHistoryCreate || previous.HasMore {
			t.Fatal("unsigned history cursor lost earlier revision")
		}
		rejected := f.call("DELETE", path, nil, strconv.Quote(current.ETag), 422)
		if mutationDecode[c.Error](t, rejected).Code != "history_revision_budget" {
			t.Fatal("ordinal overflow not rejected")
		}
		if f.instance(f.call("GET", path, nil, "", 200)).ETag != current.ETag {
			t.Fatal("ordinal overflow left partial deletion")
		}
		f.effects(1, 2, 1, 0)
	})
}
