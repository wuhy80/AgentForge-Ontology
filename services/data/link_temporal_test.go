package data

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func temporalTestLink(t *testing.T, f *transactionFixture, cardinality string, properties ...c.LinkProperty) c.CurrentDefinition {
	t.Helper()
	d := c.Definition{ID: c.NewID(), TenantID: f.p.TenantID, Kind: c.KindLink, Name: "有效期关系", Link: &c.Link{Temporal: true, SourceSchemaID: f.current.Definition.ID, TargetSchemaID: f.second.Definition.ID, Cardinality: cardinality, OnDelete: "restrict", StorageBinding: &c.LinkStorageBinding{Mode: "managed"}, Properties: properties}}
	return f.publishTestLink(t, d)
}

func temporalHTTP(t *testing.T, f *transactionFixture, method, path string, body any, etag string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader(mustMutationJSON(t, body)))
	r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
	if etag != "" {
		r.Header.Set("If-Match", `"`+etag+`"`)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("temporal %s %s: %d want %d: %s", method, path, w.Code, status, w.Body)
	}
	return w
}

type temporalPage struct {
	Data       []c.LinkInstance `json:"data"`
	AsOf       string           `json:"asOf"`
	HasMore    bool             `json:"hasMore"`
	NextCursor string           `json:"nextCursor"`
}

func TestMySQLTemporalLinkIntervalsAndValidity(t *testing.T) {
	f := newTransactionFixture(t)
	property := c.LinkProperty{ID: c.NewID(), Name: "说明", DataType: "string"}
	link := temporalTestLink(t, f, "N:M", property)
	a := f.create("TEMPORAL_SOURCE")
	b := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "target", "TEMPORAL_TARGET")}}, false, 200).Results[0]
	base := "/data/links/" + link.Definition.ID + "/instances"
	create := c.LinkWriteRequest{SourceID: a.ID, TargetID: b.ID, ValidFrom: "2020-01-01T08:00:00+08:00", ValidTo: "2020-02-01T00:00:00Z", Values: map[string]json.RawMessage{property.ID: raw("first")}}
	edge := mutationDecode[c.LinkInstance](t, temporalHTTP(t, f, "POST", base, create, "", 201))
	if edge.ValidFrom != "2020-01-01T00:00:00.000000Z" {
		t.Fatal("time not normalized")
	}
	create.ValidFrom = "2020-02-01T00:00:00Z"
	create.ValidTo = "2020-03-01T00:00:00Z"
	next := mutationDecode[c.LinkInstance](t, temporalHTTP(t, f, "POST", base, create, "", 201))
	create.ValidFrom = "2020-01-31T23:59:59.999999Z"
	conflict := temporalHTTP(t, f, "POST", base, create, "", 409)
	if bytes.Contains(conflict.Body.Bytes(), []byte(edge.ID)) {
		t.Fatal("conflicting identity leaked")
	}
	list := func(at string) temporalPage {
		return mutationDecode[temporalPage](t, temporalHTTP(t, f, "GET", base+"?direction=out&instanceId="+a.ID+"&limit=10"+at, nil, "", 200))
	}
	if page := list(""); len(page.Data) != 0 || page.AsOf == "" {
		t.Fatal("default list did not select current time")
	}
	for _, tc := range []struct {
		at string
		id string
	}{{"2020-01-01T00:00:00Z", edge.ID}, {"2020-02-01T00:00:00Z", next.ID}} {
		page := list("&asOf=" + url.QueryEscape(tc.at))
		if len(page.Data) != 1 || page.Data[0].ID != tc.id {
			t.Fatal("left-closed right-open boundary failed")
		}
	}
	if len(list("&allIntervals=true").Data) != 2 {
		t.Fatal("all intervals omitted history")
	}
	validity := base + "/" + next.ID + "/validity"
	temporalHTTP(t, f, "PUT", validity, c.LinkValidityRequest{ValidFrom: "2020-01-15T00:00:00Z"}, next.ETag, 409)
	changed := mutationDecode[c.LinkInstance](t, temporalHTTP(t, f, "PUT", validity, c.LinkValidityRequest{ValidFrom: "2020-02-01T00:00:00Z"}, next.ETag, 200))
	if changed.ValidTo != "" || string(changed.Values[property.ID]) != string(raw("first")) {
		t.Fatal("validity edit lost interval or properties")
	}
	temporalHTTP(t, f, "PUT", validity, c.LinkValidityRequest{ValidFrom: changed.ValidFrom}, next.ETag, 412)
	if page := list(""); len(page.Data) != 1 || page.Data[0].ID != next.ID {
		t.Fatal("open end not current")
	}
	f.mu.Lock()
	f.policy["link.delete"] = c.Decision{Allow: false, State: "mutation-policy-1"}
	f.mu.Unlock()
	temporalHTTP(t, f, "PUT", validity, c.LinkValidityRequest{ValidFrom: changed.ValidFrom}, changed.ETag, 403)
	f.mu.Lock()
	delete(f.policy, "link.delete")
	f.mu.Unlock()
	f.mu.Lock()
	f.policy["instance.read"] = c.Decision{Allow: true, State: "mutation-policy-1", ReadFields: []string{"*"}, RowFilter: &c.Expression{Op: "eq", Field: testFieldCode, Value: raw("INVISIBLE")}}
	f.mu.Unlock()
	temporalHTTP(t, f, "PUT", validity, c.LinkValidityRequest{ValidFrom: changed.ValidFrom}, changed.ETag, 404)
	f.mu.Lock()
	delete(f.policy, "instance.read")
	f.mu.Unlock()
	for _, suffix := range []string{"&asOf=2020-01-01", "&allIntervals=false", "&allIntervals=true&asOf=2020-01-01T00:00:00Z"} {
		temporalHTTP(t, f, "GET", base+"?direction=out&instanceId="+a.ID+"&limit=10"+suffix, nil, "", 422)
	}
	for _, body := range []c.LinkWriteRequest{{SourceID: a.ID, TargetID: b.ID}, {SourceID: a.ID, TargetID: b.ID, ValidFrom: "2020-01-01T00:00:00.0000001Z"}, {SourceID: a.ID, TargetID: b.ID, ValidFrom: "2020-02-01T00:00:00Z", ValidTo: "2020-01-01T00:00:00Z"}} {
		temporalHTTP(t, f, "POST", base, body, "", 422)
	}
	ordinary := f.addLinkDefinition(t, "N:M", "")
	temporalHTTP(t, f, "POST", "/data/links/"+ordinary.Definition.ID+"/instances", create, "", 422)
	temporalHTTP(t, f, "DELETE", base+"/"+edge.ID, nil, edge.ETag, 204)
	if len(list("&allIntervals=true").Data) != 1 {
		t.Fatal("physical deletion remained in history")
	}
}

func TestMySQLTemporalLinkTransactionAndFrozenPagination(t *testing.T) {
	f := newTransactionFixture(t)
	link := temporalTestLink(t, f, "N:M")
	a := f.create("PAGE_SOURCE")
	now := time.Now().UTC()
	start := now.Add(-time.Hour).Format(time.RFC3339Nano)
	end := now.Add(time.Hour).Format(time.RFC3339Nano)
	// Use explicit microsecond precision for the immutable transaction intent.
	start = now.Add(-time.Hour).Format("2006-01-02T15:04:05.000000Z")
	end = now.Add(time.Hour).Format("2006-01-02T15:04:05.000000Z")
	body := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "target1", "PAGE_TARGET1"), transactionCreate(f.second.Definition.ID, "target2", "PAGE_TARGET2")}, Links: []c.TransactionLinkCreate{{LinkID: link.Definition.ID, ClientKey: "edge1", Source: c.TransactionEndpoint{ID: a.ID}, Target: c.TransactionEndpoint{ClientKey: "target1"}, ValidFrom: start, ValidTo: end}, {LinkID: link.Definition.ID, ClientKey: "edge2", Source: c.TransactionEndpoint{ID: a.ID}, Target: c.TransactionEndpoint{ClientKey: "target2"}, ValidFrom: start, ValidTo: end}}}
	result := f.transaction(body, false, 200)
	if !result.Committed || len(result.LinkResults) != 2 {
		t.Fatalf("temporal transaction failed: %+v", result.Error)
	}
	if replay := f.transaction(body, true, 200); !replay.Replayed || digest(replay.LinkResults) != digest(result.LinkResults) {
		t.Fatal("temporal replay drift")
	}
	base := "/data/links/" + link.Definition.ID + "/instances"
	path := base + "?direction=out&instanceId=" + a.ID + "&limit=1"
	first := mutationDecode[temporalPage](t, temporalHTTP(t, f, "GET", path, nil, "", 200))
	if !first.HasMore || first.AsOf == "" || len(first.Data) != 1 {
		t.Fatal("temporal first page missing")
	}
	time.Sleep(time.Millisecond)
	second := mutationDecode[temporalPage](t, temporalHTTP(t, f, "GET", path+"&cursor="+url.QueryEscape(first.NextCursor), nil, "", 200))
	if second.AsOf != first.AsOf || len(second.Data) != 1 || second.Data[0].ID == first.Data[0].ID {
		t.Fatal("pagination time not frozen")
	}
	edge := result.LinkResults[0].Instance
	temporalHTTP(t, f, "PUT", base+"/"+edge.ID+"/validity", c.LinkValidityRequest{ValidFrom: start}, edge.ETag, 200)
	f.transaction(body, true, 409)
	deletedEdge := result.LinkResults[1].Instance
	deletion := c.WriteTransactionRequest{IdempotencyKey: c.NewID(), LinkDeletes: []c.TransactionLinkDelete{{LinkID: link.Definition.ID, ClientKey: "remove-temporal", ID: deletedEdge.ID, IfMatch: `"` + deletedEdge.ETag + `"`}}}
	removed := f.transaction(deletion, false, 200)
	if !removed.Committed || len(removed.LinkDeleteResults) != 1 || removed.LinkDeleteResults[0].Instance.ValidFrom != start || removed.LinkDeleteResults[0].Instance.ValidTo != end {
		t.Fatal("temporal deletion lost interval evidence")
	}
	if replay := f.transaction(deletion, true, 200); !replay.Replayed || digest(replay.LinkDeleteResults) != digest(removed.LinkDeleteResults) {
		t.Fatal("temporal delete replay changed")
	}
	bad := body
	bad.IdempotencyKey = c.NewID()
	bad.Operations = []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "target1", "ROLLBACK_TARGET")}
	bad.Links = append([]c.TransactionLinkCreate(nil), body.Links[:1]...)
	bad.Links = append(bad.Links, bad.Links[0])
	bad.Links[1].ClientKey = "duplicate-pair"
	before := transactionLinkCounts(t, f, link.Definition.ID)
	if failed := f.transaction(bad, false, 200); failed.Committed || failed.Error == nil || failed.Error.Code != "link_interval_conflict" {
		t.Fatal("overlap did not roll back all writes")
	}
	after := transactionLinkCounts(t, f, link.Definition.ID)
	if after[1] != before[1] || after[4] != before[4] {
		t.Fatal("failed temporal transaction left objects or edges")
	}
}

func TestMySQLTemporalLinkConcurrentCardinality(t *testing.T) {
	for _, cardinality := range []string{"1:1", "1:N", "N:1", "N:M"} {
		t.Run(cardinality, func(t *testing.T) {
			f := newTransactionFixture(t)
			link := temporalTestLink(t, f, cardinality)
			a := f.create("CONCURRENT_SOURCE")
			b := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "target", "CONCURRENT_TARGET")}}, false, 200).Results[0]
			body := c.WriteTransactionRequest{Links: []c.TransactionLinkCreate{{LinkID: link.Definition.ID, ClientKey: "edge", Source: c.TransactionEndpoint{ID: a.ID}, Target: c.TransactionEndpoint{ID: b.ID}, ValidFrom: "2020-01-01T00:00:00Z", ValidTo: "2021-01-01T00:00:00Z"}}}
			var wg sync.WaitGroup
			results := make(chan c.WriteTransactionResult, 2)
			failures := make(chan error, 2)
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					copy := body
					copy.IdempotencyKey = c.NewID()
					result, err := f.core.executeWriteTransaction(context.Background(), f.p, copy, false)
					if err != nil {
						failures <- err
					}
					results <- result
				}()
			}
			wg.Wait()
			close(results)
			close(failures)
			committed := 0
			for result := range results {
				if result.Committed {
					committed++
				} else if result.Error == nil || result.Error.Code != "link_interval_conflict" {
					t.Errorf("unexpected conflict result: %+v", result.Error)
				}
			}
			for err := range failures {
				t.Errorf("concurrent failure: %v", err)
			}
			if committed != 1 {
				t.Fatalf("%s overlap committed %d", cardinality, committed)
			}
			body.IdempotencyKey = c.NewID()
			body.Links[0].ValidFrom = "2021-01-01T00:00:00Z"
			body.Links[0].ValidTo = ""
			if next := f.transaction(body, false, 200); !next.Committed {
				t.Fatal("adjacent interval rejected")
			}
			otherSource := f.create("OTHER_SOURCE")
			otherTarget := f.transaction(c.WriteTransactionRequest{IdempotencyKey: c.NewID(), Operations: []c.TransactionOperation{transactionCreate(f.second.Definition.ID, "other", "OTHER_TARGET")}}, false, 200).Results[0]
			for _, sameSource := range []bool{true, false} {
				probe := body
				probe.IdempotencyKey = c.NewID()
				probe.Links = append([]c.TransactionLinkCreate(nil), body.Links...)
				probe.Links[0].ValidFrom, probe.Links[0].ValidTo = "2020-03-01T00:00:00Z", "2020-04-01T00:00:00Z"
				if sameSource {
					probe.Links[0].Target.ID = otherTarget.ID
				} else {
					probe.Links[0].Source.ID = otherSource.ID
				}
				wantConflict := cardinality == "1:1" || sameSource && cardinality == "N:1" || !sameSource && cardinality == "1:N"
				result := f.transaction(probe, false, 200)
				if wantConflict && (result.Committed || result.Error == nil || result.Error.Code != "link_interval_conflict") || !wantConflict && !result.Committed {
					t.Fatalf("cardinality %s sameSource=%v: %+v", cardinality, sameSource, result.Error)
				}
			}
		})
	}
}
