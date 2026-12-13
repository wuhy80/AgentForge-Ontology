package data

import (
	"bytes"
	"context"
	"net/http/httptest"
	"sync"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLTemporalValidityExpansionRacesCreation(t *testing.T) {
	f := newTransactionFixture(t)
	link := temporalTestLink(t, f, "1:N")
	a, b := f.create("EXPAND_A"), f.create("EXPAND_B")
	seed := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "target", "EXPAND_TARGET")}}, false, 200)
	if !seed.Committed {
		t.Fatal("target not created")
	}
	target := seed.Results[0].ID
	base := "/data/links/" + link.Definition.ID + "/instances"
	edge := mutationDecode[c.LinkInstance](t, temporalHTTP(t, f, "POST", base, c.LinkWriteRequest{SourceID: a.ID, TargetID: target, ValidFrom: "2020-01-01T00:00:00Z", ValidTo: "2020-02-01T00:00:00Z"}, "", 201))
	start := make(chan struct{})
	var wg sync.WaitGroup
	var updateStatus int
	var created c.WriteTransactionResult
	var createErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		r := httptest.NewRequest("PUT", base+"/"+edge.ID+"/validity", bytes.NewReader(mustMutationJSON(t, c.LinkValidityRequest{ValidFrom: edge.ValidFrom, ValidTo: "2020-03-01T00:00:00Z"})))
		r.SetPathValue("linkId", link.Definition.ID)
		r.SetPathValue("edgeId", edge.ID)
		r.Header.Set("If-Match", `"`+edge.ETag+`"`)
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		w := httptest.NewRecorder()
		f.core.changeLinkValidity(w, r)
		updateStatus = w.Code
	}()
	go func() {
		defer wg.Done()
		<-start
		created, createErr = f.core.executeWriteTransaction(context.Background(), f.p, c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Links: []c.TransactionLinkCreate{{LinkID: link.Definition.ID, ClientKey: "new", Source: c.TransactionEndpoint{ID: b.ID}, Target: c.TransactionEndpoint{ID: target}, ValidFrom: "2020-02-01T00:00:00Z", ValidTo: "2020-03-01T00:00:00Z"}}}, false)
	}()
	close(start)
	wg.Wait()
	if createErr != nil {
		t.Fatal(createErr)
	}
	if updateStatus == 200 {
		if created.Committed || created.Error == nil || created.Error.Code != "link_interval_conflict" {
			t.Fatalf("both expansion and conflicting creation committed: %+v", created)
		}
	} else if updateStatus != 409 || !created.Committed {
		t.Fatalf("unexpected race status=%d committed=%v error=%+v", updateStatus, created.Committed, created.Error)
	}
}
