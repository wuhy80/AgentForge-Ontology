package data

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestPostgreSQLManagedLinkLifecycle(t *testing.T) {
	t.Run("Link", func(t *testing.T) {
		testPostgreSQLLinkLifecycle(t, newManagedRelationFixture(t, "postgresql", nil))
	})
	t.Run("Composition", func(t *testing.T) {
		testPostgreSQLLinkLifecycle(t, newManagedCascadeFixture(t, "postgresql"))
	})
	t.Run("EndpointDelivery", testPostgreSQLLinkEndpointDelivery)
}

type pgLinkLifecycleClient struct {
	internal *managedReadFixture
	headers  map[string]string
	base     string
	digest   string
}

func newPGLinkLifecycleClient(t *testing.T, f *managedRelationFixture) pgLinkLifecycleClient {
	t.Helper()
	h, p := managedReceiptWorker(t, f)
	h.cfg.ServiceToken = c.NewID()
	return pgLinkLifecycleClient{
		internal: &managedReadFixture{d: f.edge, app: NewHandler(h.cfg)},
		headers:  map[string]string{"Authorization": "Bearer " + h.cfg.ServiceToken, "X-Tenant-ID": p.TenantID},
		base:     "/internal/definitions/" + f.edge.ID + "/",
		digest:   digest(f.edge),
	}
}

func (client pgLinkLifecycleClient) impact(t *testing.T, want bool) {
	t.Helper()
	var impact c.StorageDefinitionImpact
	header := client.internal.request(t, "GET", client.base+"storage-impact", nil, client.headers, 200, &impact)
	if header.Get("Cache-Control") != "no-store" || impact.HasData != want {
		t.Fatalf("unexpected Link impact: hasData=%t, want %t, cache=%q", impact.HasData, want, header.Get("Cache-Control"))
	}
}

func (client pgLinkLifecycleClient) post(t *testing.T, route string, restore, preview bool, status int, code string) {
	t.Helper()
	body := c.ManagedLinkLifecycle{Digest: client.digest, Restore: restore, Preview: preview}
	var failure c.Error
	var out any
	if code != "" {
		out = &failure
	}
	header := client.internal.request(t, "POST", client.base+route, body, client.headers, status, out)
	if failure.Code != code {
		t.Fatalf("%s (restore=%t preview=%t): got %q, want %q", route, restore, preview, failure.Code, code)
	}
	if preview && header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%s preview must not be cached", route)
	}
}

func testPostgreSQLLinkLifecycle(t *testing.T, f *managedRelationFixture) {
	client := newPGLinkLifecycleClient(t, f)
	const lifecycle = "managed-link-lifecycle"
	const deletion = "managed-storage-delete-check"
	client.impact(t, false)
	client.post(t, lifecycle, false, true, 204, "")
	client.post(t, deletion, false, true, 409, "mapping_unavailable")
	client.impact(t, false)
	client.post(t, lifecycle, false, false, 204, "")
	client.post(t, lifecycle, false, false, 204, "")
	var paused c.Error
	client.internal.request(t, "GET", client.base+"storage-impact", nil, client.headers, 409, &paused)
	if paused.Code != "mapping_unavailable" {
		t.Fatalf("paused Link impact: got %q", paused.Code)
	}
	for _, preview := range []bool{true, false} {
		client.post(t, deletion, false, preview, 204, "")
	}
	client.post(t, lifecycle, true, true, 204, "")
	var failure c.Error
	f.call(t, "POST", "/data/transactions", mixedTransactionBody(f), 409, &failure)
	if failure.Code != "mapping_unavailable" {
		t.Fatalf("paused Link write: got %q", failure.Code)
	}
	f.txCounts(t, 0, 0, 0, 0, 0, 0)

	if f.edge.Link.RequiredOwner {
		// A part created during the pause must prevent restoring mandatory ownership.
		part := c.NewID()
		f.add(t, f.right, part, "orphan", "D1", nil)
		for _, preview := range []bool{true, false} {
			client.post(t, lifecycle, true, preview, 422, "composition_orphans")
		}
		client.post(t, deletion, false, true, 204, "")
		stmt := "DELETE FROM " + pgManagedIdent(tableName(f.right.ID)) + " WHERE tenant_id=$1 AND id=$2"
		if _, err := f.engine.DB().ExecContext(t.Context(), stmt, f.right.TenantID, part); err != nil {
			t.Fatalf("remove unowned part: %T", err)
		}
	}

	client.post(t, lifecycle, true, false, 204, "")
	client.impact(t, false)
	commitMixedTransaction(t, f, mixedTransactionBody(f))
	client.impact(t, true)
	for _, preview := range []bool{true, false} {
		client.post(t, lifecycle, false, preview, 409, "definition_data_in_use")
	}
	client.impact(t, true)
}

func testPostgreSQLLinkEndpointDelivery(t *testing.T) {
	f := newManagedRelationFixture(t, "postgresql", nil)
	client := newPGLinkLifecycleClient(t, f)
	const lifecycle = "managed-storage-lifecycle"
	const deletion = "managed-storage-delete-check"
	const blocked = "definition_stage_compute_in_use"
	db, run := f.engine.DB(), c.NewID()
	exec := func(t *testing.T, stmt string, args ...any) {
		t.Helper()
		result, err := db.ExecContext(t.Context(), stmt, args...)
		if err != nil {
			t.Fatalf("seed endpoint delivery: %T state %s", err, postgresErrorCode(err))
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("expected one delivery row, got %d (%T)", n, err)
		}
	}
	// The fixture removes the outbox event and its computation by cascade.
	payload := `{"linkId":"` + f.edge.ID + `"}`
	exec(t, `INSERT INTO af_data_outbox(id,tenant_id,schema_id,entity_id,event_type,payload)
		VALUES ($1,$2,$3,$4,$5,$6)`, run, f.edge.TenantID, f.left.ID, c.NewID(), c.LifecycleLinkCreated, payload)
	exec(t, `INSERT INTO af_data_lifecycle_computations(id,fingerprint,expires_at,status)
		VALUES ($1,'',CURRENT_TIMESTAMP - INTERVAL '1 hour','pending')`, run)

	for _, tc := range []struct {
		name, kind, schema, payload string
		block                       bool
	}{
		{"Source", c.LifecycleLinkCreated, f.left.ID, payload, true},
		{"Target", c.LifecycleLinkDeleted, f.right.ID, payload, true},
		{"BrokenJSON", c.LifecycleLinkDeleted, f.right.ID, "{", true},
		{"MissingID", c.LifecycleLinkCreated, f.left.ID, "{}", true},
		{"InvalidID", c.LifecycleLinkCreated, f.left.ID, `{"linkId":"invalid"}`, true},
		{"OtherLink", c.LifecycleLinkDeleted, f.right.ID, `{"linkId":"` + c.NewID() + `"}`, false},
		{"OtherEvent", c.LifecycleUpdated, f.right.ID, "{", false},
		{"OtherSchema", c.LifecycleLinkDeleted, c.NewID(), "{", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec(t, "UPDATE af_data_outbox SET event_type=$1,schema_id=$2,payload=$3 WHERE id=$4", tc.kind, tc.schema, tc.payload, run)
			if tc.block {
				for _, preview := range []bool{true, false} {
					client.post(t, lifecycle, false, preview, 409, blocked)
				}
			} else {
				client.post(t, lifecycle, false, true, 204, "")
			}
		})
	}
	client.impact(t, false)
	exec(t, "UPDATE af_data_outbox SET event_type=$1,schema_id=$2,payload=$3 WHERE id=$4", c.LifecycleLinkCreated, f.left.ID, payload, run)
	t.Run("OtherTenant", func(t *testing.T) {
		const scope = "UPDATE af_data_outbox SET tenant_id=$1 WHERE id=$2"
		exec(t, scope, c.NewID(), run)
		defer exec(t, scope, f.edge.TenantID, run)
		client.post(t, lifecycle, false, true, 204, "")
	})
	exec(t, "UPDATE af_data_lifecycle_computations SET status='succeeded' WHERE id=$1", run)
	client.post(t, lifecycle, false, false, 204, "")
	exec(t, "UPDATE af_data_lifecycle_computations SET status='running' WHERE id=$1", run)
	for _, preview := range []bool{true, false} {
		client.post(t, deletion, false, preview, 409, blocked)
	}
	exec(t, "UPDATE af_data_lifecycle_computations SET status='failed' WHERE id=$1", run)
	client.post(t, deletion, false, false, 204, "")
}
