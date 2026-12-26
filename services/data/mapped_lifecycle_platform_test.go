package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLMappedSchemaLifecycle(t *testing.T) {
	// Dedicated registrations cannot share a source. Keep the matrix serial.
	for _, driver := range []string{"mysql", "postgresql"} {
		for _, isolation := range []string{"dedicated", "column"} {
			t.Run(driver+"/"+isolation, func(t *testing.T) {
				a := newMappedWritePlatformFixture(t, "postgresql", driver, isolation, "")
				a.rejectUnsupportedStorageImpacts()
				a.publishMappedWriteHTTP()
				a.checkMappedLifecycle()
				if isolation == "dedicated" {
					a.bindDedicatedReverseTable()
					a.publishMappedWriteHTTP()
					a.checkMappedLifecycle()
					return
				}

				// A's row stays in the shared table. B must see an empty
				// partition and be able to pause and pass deletion checks.
				table := a.current.Definition.Schema.StorageBinding.Table
				b := newMappedWritePlatformFixture(t, "postgresql", driver, isolation, table)
				b.publishMappedWriteHTTP()
				b.checkMappedLifecycle()
				a.checkMappedStorageImpact(true)
			})
		}
	}
}

func (f *mappedWriteFixture) rejectUnsupportedStorageImpacts() {
	f.t.Helper()
	split := cloneMigrationDefinition(f.current.Definition)
	split.ID = c.NewID()
	m := split.Schema.Properties[2].Mapping
	m.Table, m.KeyColumn, m.TenantColumn = "other_table", "id", split.Schema.StorageBinding.TenantColumn
	link := pgDDLTestLink("1:1")
	link.TenantID = f.source.TenantID
	external := cloneMigrationDefinition(link)
	external.ID = c.NewID()
	external.Link.StorageBinding = &c.LinkStorageBinding{Mode: "foreign_key", DataSourceID: f.source.ID, ForeignKeySide: "source", ForeignKeyColumn: "parent_id"}
	definitions := []c.Definition{split, external}
	f.mu.Lock()
	f.extra = make(map[string]c.CurrentDefinition)
	for _, d := range definitions {
		f.extra[d.ID] = c.CurrentDefinition{Definition: d, ETag: digest(d), Status: "active"}
	}
	f.mu.Unlock()
	for _, d := range definitions {
		w := f.request("GET", "/internal/definitions/"+d.ID+"/storage-impact", nil, "")
		f.requireStatus(w, 422)
		if mutationDecode[c.Error](f.t, w).Code != "unsupported_storage_impact" {
			f.t.Fatal("unsupported storage should be rejected before gate lookup")
		}
	}
}

func (f *mappedWriteFixture) checkMappedStorageImpact(want bool) {
	f.t.Helper()
	w := f.request("GET", "/internal/definitions/"+f.current.Definition.ID+"/storage-impact", nil, "")
	f.requireStatus(w, 200)
	if w.Header().Get("Cache-Control") != "no-store" || mutationDecode[c.StorageDefinitionImpact](f.t, w).HasData != want {
		f.t.Fatalf("expected an uncached mapped storage impact with hasData=%t", want)
	}
}

func (f *mappedWriteFixture) checkMappedLifecycle() {
	f.t.Helper()
	const lifecycle = "managed-storage-lifecycle"
	const deletion = "managed-storage-delete-check"
	base := "/internal/definitions/" + f.current.Definition.ID + "/"
	call := func(route string, restore, preview bool, conflict string) {
		f.t.Helper()
		cmd := c.ManagedLinkLifecycle{Digest: f.current.ETag, Restore: restore, Preview: preview}
		w := f.request("POST", base+route, cmd, "")
		if conflict != "" {
			f.requireStatus(w, 409)
			if got := mutationDecode[c.Error](f.t, w).Code; got != conflict {
				f.t.Fatalf("%s preview=%t: got %s, want %s", route, preview, got, conflict)
			}
			return
		}
		f.requireStatus(w, 204)
		if preview && w.Header().Get("Cache-Control") != "no-store" {
			f.t.Fatal("lifecycle preview must not be cached")
		}
	}

	f.checkMappedStorageImpact(false)
	call(deletion, false, false, "mapping_unavailable")
	call(lifecycle, false, true, "")
	f.checkMappedStorageImpact(false)
	call(lifecycle, false, false, "")
	for _, preview := range []bool{true, false} {
		call(deletion, false, preview, "")
	}
	w := f.request("GET", base+"storage-impact", nil, "")
	f.requireStatus(w, 409)
	if mutationDecode[c.Error](f.t, w).Code != "mapping_unavailable" {
		f.t.Fatal("deletion checks must leave the mapping paused")
	}

	// An external writer can add a row after admission closes. Both deletion
	// checks must re-read the source, while restore only requires a valid catalog.
	driver := f.source.Driver
	table, err := sourceQuote(driver, f.current.Definition.Schema.StorageBinding.Table)
	if err != nil {
		f.t.Fatal(err)
	}
	insert := "INSERT INTO " + table + " (id,code,amount) VALUES (?,?,?)"
	args := []any{c.NewID(), "same-key", "1.0000"}
	if f.source.TenantIsolation == "column" {
		insert = "INSERT INTO " + table + " (id,code,amount,tenant_id) VALUES (?,?,?,?)"
		args = append(args, f.source.TenantID)
	}
	if _, err := f.db.ExecContext(f.ctx, sourceBind(driver, insert), args...); err != nil {
		f.t.Fatal("could not seed isolated mapped source while paused")
	}
	for _, preview := range []bool{true, false} {
		call(deletion, false, preview, "definition_data_in_use")
	}
	recovery := c.ManagedLinkLifecycle{Digest: f.current.ETag, Restore: true, Preview: true}
	w = f.request("POST", base+"managed-storage-recovery", recovery, "")
	f.requireStatus(w, 204)
	if w.Header().Get("X-Ontology-Storage-Status") != "lifecycle_paused" || w.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatal("recovery preview must report the paused gate without caching")
	}
	f.requireStatus(f.request("GET", base+"storage-impact", nil, ""), 409)
	call(lifecycle, true, false, "")
	f.checkMappedStorageImpact(true)
	for _, preview := range []bool{true, false} {
		call(lifecycle, false, preview, "definition_data_in_use")
	}
	f.checkMappedStorageImpact(true)
}
