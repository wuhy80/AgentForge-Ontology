package data

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedLinkTopology(t *testing.T) {
	for _, tc := range []struct{ topology, cardinality string }{{"tree", "1:N"}, {"dag", "N:M"}} {
		t.Run(tc.topology, func(t *testing.T) {
			f, link := newTransactionLinkTopologyFixture(t, tc.cardinality, tc.topology)
			a, b, d, e := f.create("ROOT"), f.create("CHILD"), f.create("ALTERNATE"), f.create("CONCURRENT")
			create := func(from, to string) *httptest.ResponseRecorder {
				raw, _ := json.Marshal(c.LinkWriteRequest{SourceID: from, TargetID: to})
				r := httptest.NewRequest("POST", "/data/links/"+link.Definition.ID+"/instances", bytes.NewReader(raw))
				r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
				w := httptest.NewRecorder()
				f.handler.ServeHTTP(w, r)
				return w
			}
			first := create(a.ID, b.ID)
			if first.Code != 201 || create(a.ID, a.ID).Code != 409 || create(b.ID, a.ID).Code != 409 {
				t.Fatal("topology did not admit a valid edge and reject cycles")
			}
			old := mutationDecode[c.LinkInstance](t, first)
			otherParent := create(d.ID, b.ID)
			if tc.topology == "tree" && otherParent.Code != 409 || tc.topology == "dag" && otherParent.Code != 201 {
				t.Fatalf("unexpected parent count check: HTTP %d", otherParent.Code)
			}
			work := c.WriteTransactionRequest{IdempotencyKey: c.NewID(),
				LinkDeletes: []c.TransactionLinkDelete{{LinkID: old.LinkID, ID: old.ID, IfMatch: `"` + old.ETag + `"`, ClientKey: "old"}},
				Links:       []c.TransactionLinkCreate{{LinkID: old.LinkID, ClientKey: "new", Source: c.TransactionEndpoint{ID: e.ID}, Target: c.TransactionEndpoint{ID: b.ID}}}}
			result := f.transaction(work, false, 200)
			if !result.Committed || len(result.LinkResults) != 1 || len(result.LinkDeleteResults) != 1 {
				t.Fatalf("atomic replacement failed: %+v", result.Error)
			}
			moved := result.LinkResults[0].Instance
			if replay := f.transaction(work, false, 200); !replay.Committed || !replay.Replayed {
				t.Fatal("replacement did not replay its original receipt")
			}
			work.IdempotencyKey = c.NewID()
			work.LinkDeletes[0].ID, work.LinkDeletes[0].IfMatch = moved.ID, `"`+moved.ETag+`"`
			work.Operations = []c.TransactionOperation{transactionCreate(f.current.Definition.ID, "object", "ROLLBACK")}
			work.Links[0].Source.ID, work.Links[0].Target.ID = b.ID, b.ID
			count := f.transactionCounts()
			result = f.transaction(work, false, 200)
			if result.Committed || result.Error == nil || result.Error.Code != "link_topology_conflict" || f.transactionCounts()[0] != count[0] {
				t.Fatal("transactional cycle did not roll back object write")
			}
			var edgeExists bool
			if err := f.engine.DB().QueryRow("SELECT EXISTS(SELECT 1 FROM "+quote(linkTableName(moved.LinkID))+
				" WHERE tenant_id=? AND id=?)", f.p.TenantID, moved.ID).Scan(&edgeExists); err != nil || !edgeExists {
				t.Fatal("failed replacement did not preserve its original edge")
			}
			x, y := f.create("X"), f.create("Y")
			start, statuses := make(chan struct{}), make(chan int, 2)
			for _, edge := range [][2]string{{x.ID, y.ID}, {y.ID, x.ID}} {
				go func() { <-start; statuses <- create(edge[0], edge[1]).Code }()
			}
			close(start)
			left, right := <-statuses, <-statuses
			if !(left == 201 && right == 409 || left == 409 && right == 201) {
				t.Fatalf("concurrent reverse edges returned %d and %d", left, right)
			}
			if _, err := f.engine.DB().Exec("INSERT INTO "+quote(linkTableName(old.LinkID))+
				" (tenant_id,id,source_id,target_id,etag) VALUES (?,?,?,?,?)", f.p.TenantID, c.NewID(), b.ID, e.ID, c.NewID()); err != nil {
				t.Fatal(err)
			}
			req := c.PrepareRequest{OperationID: c.NewID(), Definition: link.Definition, PreviousDigest: link.ETag, Digest: link.ETag}
			for _, endpoint := range []string{"preview", "prepare"} {
				r := httptest.NewRequest("POST", "/internal/publications/"+endpoint, bytes.NewReader(mustMutationJSON(t, req)))
				r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
				r.Header.Set("X-Tenant-ID", f.p.TenantID)
				w := httptest.NewRecorder()
				f.handler.ServeHTTP(w, r)
				if w.Code != 409 {
					t.Fatalf("existing cycle not rejected by %s: %d %s", endpoint, w.Code, w.Body.String())
				}
			}
			checkGate := func(want string) {
				t.Helper()
				var status string
				if err := f.engine.DB().QueryRow("SELECT status FROM af_data_gates WHERE tenant_id=? AND definition_id=?",
					f.p.TenantID, old.LinkID).Scan(&status); err != nil || status != want {
					t.Fatalf("expected storage gate %s, got %s (%v)", want, status, err)
				}
			}
			checkGate("ready")
			if _, err := f.engine.DB().Exec("UPDATE af_data_gates SET status='lifecycle_paused' WHERE tenant_id=? AND definition_id=?", f.p.TenantID, old.LinkID); err != nil {
				t.Fatal(err)
			}
			for _, preview := range []bool{true, false} {
				body := c.ManagedLinkLifecycle{Digest: link.ETag, Restore: true, Preview: preview}
				r := httptest.NewRequest("POST", "/internal/definitions/"+old.LinkID+"/managed-storage-lifecycle", bytes.NewReader(mustMutationJSON(t, body)))
				r.Header.Set("Authorization", "Bearer "+f.core.cfg.ServiceToken)
				r.Header.Set("X-Tenant-ID", f.p.TenantID)
				w := httptest.NewRecorder()
				f.handler.ServeHTTP(w, r)
				if w.Code != 409 {
					t.Fatalf("existing cycle was allowed to recover: HTTP %d", w.Code)
				}
				checkGate("lifecycle_paused")
			}
		})
	}
}
