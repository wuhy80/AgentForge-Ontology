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
			sourceID := f.sources[0].ID
			suffix := strings.ReplaceAll(c.NewID(), "-", "")[:12]
			other := strings.ToUpper(f.tenant)
			endpoint := func(table string) c.Definition {
				t.Helper()
				f.createTable(0, table, "tenant VARCHAR(128) NOT NULL,id BIGINT NOT NULL,code VARCHAR(255) NOT NULL,fk BIGINT NULL,PRIMARY KEY(tenant,id)")
				// Distinct IDs also work with a case-insensitive MySQL primary key.
				f.exec(0, "INSERT INTO "+f.qualified(0, table)+" (tenant,id,code,fk) VALUES (?,1,'a',NULL),(?,2,'b',2)", f.tenant, other)
				d := c.Definition{ID: c.NewID(), TenantID: f.tenant, CategoryID: c.NewID(), GroupID: c.NewID(), Kind: c.KindSchema, Name: table,
					Schema: &c.Schema{Mode: "db_2_schema", StorageLayout: "single",
						StorageBinding: &c.StorageBinding{DataSourceID: sourceID, Table: table, IDColumn: "id", TenantColumn: "tenant"},
						Properties: []c.Property{{ID: c.NewID(), Name: "编码", DataType: "string", Required: true,
							Mapping: &c.PropertyMapping{DataSourceID: sourceID, Column: "code"}}}}}
				publishRowDefinition(t, f, d)
				return d
			}
			left, right := endpoint("lc_left_"+suffix), endpoint("lc_right_"+suffix)
			edge := "lc_edge_" + suffix
			f.createTable(0, edge, "tenant VARCHAR(128) NOT NULL,src BIGINT NOT NULL,dst BIGINT NOT NULL,PRIMARY KEY(tenant,src,dst)")
			insert := "INSERT INTO " + f.qualified(0, edge) + " (tenant,src,dst) VALUES "
			f.exec(0, insert+"(?,2,2)", other)
			for _, tc := range []struct {
				cardinality string
				binding     c.LinkStorageBinding
				seed        string
			}{
				{"N:M", c.LinkStorageBinding{Mode: "junction", DataSourceID: sourceID, Table: edge, SourceColumn: "src", TargetColumn: "dst", TenantColumn: "tenant"}, insert + "(?,1,1)"},
				{"N:1", c.LinkStorageBinding{Mode: "foreign_key", DataSourceID: sourceID, ForeignKeySide: "source", ForeignKeyColumn: "fk"},
					"UPDATE " + f.qualified(0, left.Schema.StorageBinding.Table) + " SET fk=1 WHERE tenant=? AND id=1"},
				{"1:N", c.LinkStorageBinding{Mode: "foreign_key", DataSourceID: sourceID, ForeignKeySide: "target", ForeignKeyColumn: "fk"},
					"UPDATE " + f.qualified(0, right.Schema.StorageBinding.Table) + " SET fk=1 WHERE tenant=? AND id=1"},
			} {
				d := pgDDLTestLink(tc.cardinality)
				d.TenantID, d.CategoryID, d.GroupID = f.tenant, left.CategoryID, left.GroupID
				d.Name = "映射关系" + tc.binding.Mode + tc.binding.ForeignKeySide
				d.Link.SourceSchemaID, d.Link.TargetSchemaID = left.ID, right.ID
				d.Link.ForwardName, d.Link.ReverseName, d.Link.StorageBinding = "指向", "来自", &tc.binding
				publishRowDefinition(t, f, d)
				checkPostgreSQLMappedLinkLifecycle(t, f, d, right, tc.seed)
			}
		})
	}
}

func checkPostgreSQLMappedLinkLifecycle(t *testing.T, f *mappedIntegrationFixture, d, target c.Definition, seed string) {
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
	client.post(t, deletion, false, false, 409, "mapping_unavailable")
	client.post(t, lifecycle, false, true, 204, "")
	client.impact(t, false)
	client.post(t, lifecycle, false, false, 204, "")
	for _, preview := range []bool{true, false} {
		client.post(t, deletion, false, preview, 204, "")
	}
	client.internal.request(t, "GET", client.base+"storage-impact", nil, client.headers, 409, nil)

	// Even registrations of the same physical database have distinct identities.
	cross := cloneMigrationDefinition(target)
	cross.Schema.StorageBinding.DataSourceID = f.sources[1].ID
	cross.Schema.Properties[0].Mapping.DataSourceID = f.sources[1].ID
	f.mu.Lock()
	original := f.current[target.ID]
	f.current[target.ID] = c.CurrentDefinition{Definition: cross, ETag: digest(cross), Status: "active"}
	f.mu.Unlock()
	var rejected c.Error
	client.internal.request(t, "GET", client.base+"storage-impact", nil, client.headers, 422, &rejected)
	if rejected.Code != "cross_source_link_unsupported" {
		t.Fatalf("cross-source storage impact returned %q", rejected.Code)
	}
	client.post(t, deletion, false, false, 409, "mapping_unavailable")
	client.post(t, lifecycle, true, false, 409, "mapping_unavailable")
	f.mu.Lock()
	f.current[target.ID] = original
	f.mu.Unlock()

	// Only the fixture writes to the external source. Deletion must re-read
	// it after pausing. Restore only needs a valid mapping.
	f.exec(0, seed, f.tenant)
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
