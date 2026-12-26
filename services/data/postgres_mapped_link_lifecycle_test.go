package data

import (
	"os"
	"strings"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLMappedLinkLifecycle(t *testing.T) {
	for _, backend := range []struct{ driver, env string }{{"mysql", "MYSQL_SOURCE_TEST_DSN"}, {"postgresql", "POSTGRES_SOURCE_TEST_DSN"}} {
		t.Run(backend.driver, func(t *testing.T) {
			dsn := os.Getenv(backend.env)
			f := newMappedPlatformSourcePair(t, "postgresql", backend.driver, dsn, backend.driver, dsn)
			testPostgreSQLMappedLinkLifecycle(t, f, 0, 0)
		})
	}
}

func TestPostgreSQLCrossSourceLinkLifecycle(t *testing.T) {
	for owner, name := range []string{"mysql_edges", "postgres_edges"} {
		t.Run(name, func(t *testing.T) {
			f := newMappedPlatformSourcePair(t, "postgresql", "mysql", os.Getenv("MYSQL_SOURCE_TEST_DSN"), "postgresql", os.Getenv("POSTGRES_SOURCE_TEST_DSN"))
			testPostgreSQLMappedLinkLifecycle(t, f, 1, owner)
		})
	}
}

func testPostgreSQLMappedLinkLifecycle(t *testing.T, f *mappedIntegrationFixture, targetIndex, edgeOwner int) {
	t.Helper()
	suffix := strings.ReplaceAll(c.NewID(), "-", "")[:12]
	other := strings.ToUpper(f.tenant)
	endpoint := func(index int, table string) c.Definition {
		t.Helper()
		sourceID := f.sources[index].ID
		f.createTable(index, table, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,code VARCHAR(255) NOT NULL,fk BIGINT NULL,PRIMARY KEY(tenant,id)")
		// Distinct IDs also work with a case-insensitive MySQL primary key.
		f.exec(index, "INSERT INTO "+f.qualified(index, table)+" (tenant,id,code,fk) VALUES (?,1,'a',NULL),(?,2,'b',2)", f.tenant, other)
		d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: table,
			Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single",
				StorageBinding: &c.StorageBinding{DataSourceID: sourceID, Table: table, IDColumn: "id", TenantColumn: "tenant"},
				Properties: []c.Property{{ID: c.NewID(), Name: "编码", DataType: "string", Required: true,
					Mapping: &c.PropertyMapping{DataSourceID: sourceID, Column: "code"}}}}}
		publishRowDefinition(t, f, d)
		return d
	}
	left, right := endpoint(0, "lc_left_"+suffix), endpoint(targetIndex, "lc_right_"+suffix)
	run := func(cardinality string, binding c.LinkStorageBinding, seed string) {
		t.Helper()
		d := pgDDLTestLink(cardinality)
		d.TenantID, d.CategoryID, d.GroupID = f.tenant, left.CategoryID, left.GroupID
		d.Name = "映射关系" + binding.Mode + binding.ForeignKeySide
		d.Link.SourceSchemaID, d.Link.TargetSchemaID = left.ID, right.ID
		d.Link.ForwardName, d.Link.ReverseName, d.Link.StorageBinding = "指向", "来自", &binding
		publishRowDefinition(t, f, d)
		checkPostgreSQLMappedLinkLifecycle(t, f, d, right, targetIndex, func() { f.exec(edgeOwner, seed, f.tenant) })
	}

	edge := "lc_edge_" + suffix
	table := f.qualified(edgeOwner, edge)
	f.createTable(edgeOwner, edge, "tenant VARCHAR(128) NOT NULL,src BIGINT NOT NULL,dst BIGINT NOT NULL,PRIMARY KEY(tenant,src,dst)")
	if targetIndex != 0 {
		f.exec(edgeOwner, "CREATE INDEX lc_reverse_"+suffix+" ON "+table+" (tenant,dst,src)")
	}
	insert := "INSERT INTO " + table + " (tenant,src,dst) VALUES "
	f.exec(edgeOwner, insert+"(?,2,2)", other)
	sourceID := f.sources[edgeOwner].ID
	run("N:M", c.LinkStorageBinding{Mode: "junction", DataSourceID: sourceID, Table: edge, SourceColumn: "src", TargetColumn: "dst", TenantColumn: "tenant"}, insert+"(?,1,1)")
	if targetIndex != 0 {
		return
	}
	run("N:1", c.LinkStorageBinding{Mode: "foreign_key", DataSourceID: sourceID, ForeignKeySide: "source", ForeignKeyColumn: "fk"},
		"UPDATE "+f.qualified(0, left.Schema.StorageBinding.Table)+" SET fk=1 WHERE tenant=? AND id=1")
	run("1:N", c.LinkStorageBinding{Mode: "foreign_key", DataSourceID: sourceID, ForeignKeySide: "target", ForeignKeyColumn: "fk"},
		"UPDATE "+f.qualified(0, right.Schema.StorageBinding.Table)+" SET fk=1 WHERE tenant=? AND id=1")
}

func checkPostgreSQLMappedLinkLifecycle(t *testing.T, f *mappedIntegrationFixture, d, target c.Definition, targetIndex int, seed func()) {
	t.Helper()
	client := pgLinkLifecycleClient{
		internal: &managedReadFixture{d: d, app: f.app},
		headers:  map[string]string{"Authorization": "Bearer " + f.service, "X-Tenant-ID": f.tenant},
		base:     "/internal/definitions/" + d.ID + "/",
		digest:   digest(d),
	}
	const lifecycle = "managed-storage-lifecycle"
	const deletion = "managed-storage-delete-check"
	// Another tenant's edge and this tenant's NULL foreign keys are not facts.
	client.impact(t, false)
	const setStatus = "UPDATE af_data_gates SET status=? WHERE tenant_id=? AND definition_id=?"
	f.changePlatformRow(t, setStatus, "lifecycle_paused", f.tenant, target.ID)
	var unavailable c.Error
	client.internal.request(t, "GET", client.base+"storage-impact", nil, client.headers, 409, &unavailable)
	if unavailable.Code != "mapping_unavailable" {
		t.Fatalf("paused endpoint returned %q", unavailable.Code)
	}
	f.changePlatformRow(t, setStatus, "ready", f.tenant, target.ID)

	// Keep both gates ready so impact reaches the actual source catalog.
	rename := "ALTER TABLE " + f.qualified(targetIndex, target.Schema.StorageBinding.Table) + " RENAME COLUMN "
	f.exec(targetIndex, rename+"code TO missing_code")
	var drift c.Error
	client.internal.request(t, "GET", client.base+"storage-impact", nil, client.headers, 409, &drift)
	if drift.Code != "source_drift" {
		t.Fatalf("changed endpoint column returned %q", drift.Code)
	}
	f.exec(targetIndex, rename+"missing_code TO code")
	client.impact(t, false)
	client.post(t, deletion, false, false, 409, "mapping_unavailable")
	client.post(t, lifecycle, false, true, 204, "")
	client.impact(t, false)
	client.post(t, lifecycle, false, false, 204, "")
	for _, preview := range []bool{true, false} {
		client.post(t, deletion, false, preview, 204, "")
	}
	client.internal.request(t, "GET", client.base+"storage-impact", nil, client.headers, 409, nil)

	// A paused Link still has to revalidate the physical mapping for both operations.
	f.exec(targetIndex, rename+"code TO missing_code")
	client.post(t, deletion, false, false, 409, "mapping_unavailable")
	client.post(t, lifecycle, true, false, 409, "mapping_unavailable")
	f.exec(targetIndex, rename+"missing_code TO code")
	client.post(t, deletion, false, false, 204, "")

	// Only the fixture writes to the external source. Deletion must re-read
	// it after pausing. Restore only needs a valid mapping.
	seed()
	for _, preview := range []bool{true, false} {
		client.post(t, deletion, false, preview, 409, "definition_data_in_use")
	}
	recovery := c.ManagedLinkLifecycle{Digest: client.digest, Restore: true, Preview: true}
	header := client.internal.request(t, "POST", client.base+"managed-storage-recovery", recovery, client.headers, 204, nil)
	if header.Get("X-Ontology-Storage-Status") != "lifecycle_paused" || header.Get("Cache-Control") != "no-store" {
		t.Fatal("recovery preview must report the paused Link without caching")
	}
	client.internal.request(t, "GET", client.base+"storage-impact", nil, client.headers, 409, nil)
	client.post(t, lifecycle, true, false, 204, "")
	client.impact(t, true)
	for _, preview := range []bool{true, false} {
		client.post(t, lifecycle, false, preview, 409, "definition_data_in_use")
	}
	client.impact(t, true)
}
