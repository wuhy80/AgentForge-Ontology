package data

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"sync"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestMySQLManagedLinkValidity(t *testing.T) {
	testManagedLinkValidity(t, "mysql")
}

func TestPostgreSQLManagedLinkValidity(t *testing.T) {
	testManagedLinkValidity(t, "postgresql")
}

type managedValidityFixture struct {
	*managedRelationFixture
	t    *testing.T
	base string
}

func (f managedValidityFixture) checkWrite(h http.Header, got, want c.LinkInstance) {
	f.t.Helper()
	if !uuidPattern.MatchString(got.ID) || !uuidPattern.MatchString(got.ETag) || got.ETag == want.ETag || h.Get("ETag") != strconv.Quote(got.ETag) {
		f.t.Fatal("missing fact ID, unchanged ETag or invalid strong ETag header")
	}
	if want.ID == "" {
		want.ID = got.ID
	}
	want.ETag = got.ETag
	if !reflect.DeepEqual(got, want) {
		f.t.Fatal("unexpected fact identity, validity or properties in write response")
	}
}

func (f managedValidityFixture) create(body c.LinkWriteRequest) c.LinkInstance {
	f.t.Helper()
	var edge c.LinkInstance
	h := f.request(f.t, "POST", f.base, body, nil, 201, &edge)
	f.checkWrite(h, edge, c.LinkInstance{LinkID: f.edge.ID, SourceID: body.SourceID, TargetID: body.TargetID,
		ValidFrom: body.ValidFrom, ValidTo: body.ValidTo, Values: body.Values})
	return edge
}

func (f managedValidityFixture) correct(previous c.LinkInstance, from, to string) c.LinkInstance {
	f.t.Helper()
	var edge c.LinkInstance
	h := f.request(f.t, "PUT", f.base+"/"+previous.ID+"/validity", c.LinkValidityRequest{ValidFrom: from, ValidTo: to},
		map[string]string{"If-Match": strconv.Quote(previous.ETag)}, 200, &edge)
	previous.ValidFrom, previous.ValidTo = from, to
	f.checkWrite(h, edge, previous)
	return edge
}

func (f managedValidityFixture) reject(method, path string, body any, match string, status int, code string, hidden ...string) {
	f.t.Helper()
	var headers map[string]string
	if match != "" {
		headers = map[string]string{"If-Match": match}
	}
	var response json.RawMessage
	f.request(f.t, method, path, body, headers, status, &response)
	var failure c.Error
	if json.Unmarshal(response, &failure) != nil || failure.Code != code {
		f.t.Fatalf("got error %q, want %q", failure.Code, code)
	}
	for _, value := range hidden {
		if bytes.Contains(response, []byte(value)) {
			f.t.Fatal("conflict disclosed another fact")
		}
	}
}

func (f managedValidityFixture) facts(direction, anchor, at string, want ...c.LinkInstance) {
	f.t.Helper()
	path := f.base + "?direction=" + direction + "&instanceId=" + anchor + "&limit=10"
	if at == "" {
		path += "&allIntervals=true"
	} else {
		path += "&asOf=" + url.QueryEscape(at)
	}
	var page temporalPage
	f.call(f.t, "GET", path, nil, 200, &page)
	if page.AsOf != at || page.HasMore || page.NextCursor != "" || len(page.Data) != len(want) {
		f.t.Fatalf("%s facts at %q: got %d, want %d, or unexpected page metadata", direction, at, len(page.Data), len(want))
	}
	expected := make(map[string]c.LinkInstance, len(want))
	for _, edge := range want {
		expected[edge.ID] = edge
	}
	for _, edge := range page.Data {
		if original, ok := expected[edge.ID]; !ok || !reflect.DeepEqual(edge, original) {
			f.t.Fatal("persisted fact, ETag, interval or properties differ from expected state")
		}
		delete(expected, edge.ID)
	}
}

func (f managedValidityFixture) checkEvents(created, updated, deleted int) {
	f.t.Helper()
	for event, want := range map[string]int{"": created + updated + deleted, "link.created": created, "link.updated": updated, "link.deleted": deleted} {
		if got := f.events(f.t, event); got != want {
			f.t.Fatalf("outbox %q: got %d, want %d", event, got, want)
		}
	}
}

func testManagedLinkValidity(t *testing.T, driver string) {
	const (
		start  = "2020-01-01T00:00:00.123456Z"
		before = "2020-01-31T23:59:59.999999Z"
		cut    = "2020-02-01T00:00:00.000000Z"
		end    = "2020-03-01T00:00:00.000000Z"
	)
	setup := func(t *testing.T, cardinality string, properties ...c.LinkProperty) (managedValidityFixture, c.LinkWriteRequest) {
		t.Helper()
		f := newManagedRelationFixture(t, driver, func(link *c.Link) {
			link.Temporal, link.Cardinality, link.Properties = true, cardinality, properties
		})
		body := c.LinkWriteRequest{SourceID: c.NewID(), TargetID: c.NewID(), ValidFrom: start, ValidTo: cut}
		f.add(t, f.left, body.SourceID, "A", "left", nil)
		f.add(t, f.right, body.TargetID, "X", "right", nil)
		return managedValidityFixture{f, t, "/data/links/" + f.edge.ID + "/instances"}, body
	}

	t.Run("IntervalsAndRollback", func(t *testing.T) {
		note := c.NewID()
		f, body := setup(t, "N:M", c.LinkProperty{ID: note, Name: "说明", DataType: "string"})
		body.ValidFrom, body.ValidTo = "2020-01-01T08:00:00.123456+08:00", "2020-01-31T19:00:00-05:00"
		body.Values = map[string]json.RawMessage{note: raw("first")}
		var first c.LinkInstance
		h := f.request(t, "POST", f.base, body, nil, 201, &first)
		f.checkWrite(h, first, c.LinkInstance{LinkID: f.edge.ID, SourceID: body.SourceID, TargetID: body.TargetID,
			ValidFrom: start, ValidTo: cut, Values: body.Values})
		body.Values = map[string]json.RawMessage{note: raw("second")}
		body.ValidFrom, body.ValidTo = before, end
		f.reject("POST", f.base, body, "", 409, "link_interval_conflict", first.ID, first.ETag, start, "first")
		body.ValidFrom = cut
		second := f.create(body)
		f.facts("out", body.SourceID, start, first)
		f.facts("in", body.TargetID, before, first)
		f.facts("out", body.SourceID, cut, second)
		f.facts("out", body.SourceID, end)

		path, match := f.base+"/"+second.ID+"/validity", strconv.Quote(second.ETag)
		f.reject("PUT", path, c.LinkValidityRequest{ValidFrom: before}, match, 409, "link_interval_conflict", first.ID, first.ETag, "first")
		f.facts("out", body.SourceID, "", first, second)
		f.checkEvents(2, 0, 0)

		opened := f.correct(second, cut, "")
		f.facts("in", body.TargetID, end, opened)
		f.reject("PUT", path, c.LinkValidityRequest{ValidFrom: cut, ValidTo: end}, match, 412, "precondition_failed")
		body.ValidFrom, body.ValidTo = end, ""
		f.reject("POST", f.base, body, "", 409, "link_interval_conflict")
		closed := f.correct(opened, "2020-02-01T00:00:00.000001Z", end)
		f.facts("out", body.SourceID, cut)
		f.facts("in", body.TargetID, closed.ValidFrom, closed)
		f.facts("out", body.SourceID, end)
		f.facts("out", body.SourceID, "", first, closed)
		f.checkEvents(2, 2, 0)

		f.request(t, "DELETE", f.base+"/"+closed.ID, nil, map[string]string{"If-Match": strconv.Quote(closed.ETag)}, 204, nil)
		f.facts("in", body.TargetID, closed.ValidFrom)
		f.facts("out", body.SourceID, "", first)
		f.reject("PUT", path, c.LinkValidityRequest{ValidFrom: cut}, strconv.Quote(closed.ETag), 404, "not_found")
		f.checkEvents(2, 2, 1)
	})

	t.Run("ValidationAndPreconditions", func(t *testing.T) {
		f, body := setup(t, "N:M")
		invalid := []c.LinkValidityRequest{
			{}, {ValidFrom: "2020-01-01T00:00:00"}, {ValidFrom: "2020-02-30T00:00:00Z"},
			{ValidFrom: "2020-01-01T00:00:00.1234567Z"}, {ValidFrom: start, ValidTo: "2020-01-02T00:00:00.0000001Z"},
			{ValidFrom: cut, ValidTo: "2020-01-31T19:00:00-05:00"}, {ValidFrom: end, ValidTo: cut},
		}
		for _, bad := range invalid {
			probe := body
			probe.ValidFrom, probe.ValidTo = bad.ValidFrom, bad.ValidTo
			f.reject("POST", f.base, probe, "", 422, "invalid_link_validity")
		}
		f.facts("out", body.SourceID, "")
		f.checkEvents(0, 0, 0)
		edge := f.create(body)
		path, tag := f.base+"/"+edge.ID+"/validity", strconv.Quote(edge.ETag)
		for _, bad := range invalid {
			f.reject("PUT", path, bad, tag, 422, "invalid_link_validity")
		}
		change := c.LinkValidityRequest{ValidFrom: start}
		for _, match := range []string{"", "*", edge.ETag, "W/" + tag} {
			f.reject("PUT", path, change, match, 428, "precondition_required")
		}
		f.reject("PUT", path+"?allIntervals=true", change, tag, 422, "invalid_link_validity")
		f.facts("out", body.SourceID, "", edge)
		f.checkEvents(1, 0, 0)
	})

	t.Run("PlainLinkRejectsValidity", func(t *testing.T) {
		relation := newManagedRelationFixture(t, driver, nil)
		f := managedValidityFixture{relation, t, "/data/links/" + relation.edge.ID + "/instances"}
		body := c.LinkWriteRequest{SourceID: c.NewID(), TargetID: c.NewID(), ValidFrom: start}
		f.add(t, f.left, body.SourceID, "A", "left", nil)
		f.add(t, f.right, body.TargetID, "X", "right", nil)
		f.reject("POST", f.base, body, "", 422, "invalid_link_validity")
		body.ValidFrom = ""
		edge := f.create(body)
		f.reject("PUT", f.base+"/"+edge.ID+"/validity", c.LinkValidityRequest{ValidFrom: start},
			strconv.Quote(edge.ETag), 422, "invalid_link_validity")
		var page temporalPage
		f.call(t, "GET", f.base+"?direction=out&instanceId="+body.SourceID+"&limit=10", nil, 200, &page)
		if page.AsOf != "" || !reflect.DeepEqual(page.Data, []c.LinkInstance{edge}) {
			t.Fatal("rejected interval changed a non-temporal fact")
		}
		f.checkEvents(1, 0, 0)
	})

	t.Run("AuthorizationAndProperties", func(t *testing.T) {
		note, secret := c.NewID(), c.NewID()
		f, body := setup(t, "N:M", c.LinkProperty{ID: note, Name: "说明", DataType: "string"},
			c.LinkProperty{ID: secret, Name: "内部备注", DataType: "string"})
		body.Values = map[string]json.RawMessage{note: raw("visible"), secret: raw("hidden")}
		allow := c.Decision{Allow: true, State: "policy", ReadFields: []string{"*"}, WriteFields: []string{"*"}}
		ops := []string{"link.query", "link.create", "link.delete"}
		for _, op := range ops {
			f.set(t, op, f.edge.ID, allow)
		}
		restricted := c.Decision{Allow: true, State: allow.State, LinkPropertyScope: true, WriteFields: []string{note}}
		f.set(t, "link.create", f.edge.ID, restricted)
		f.reject("POST", f.base, body, "", 403, "forbidden_field")
		f.set(t, "link.create", f.edge.ID, allow)
		edge := f.create(body)
		path, tag := f.base+"/"+edge.ID+"/validity", strconv.Quote(edge.ETag)
		change := c.LinkValidityRequest{ValidFrom: start, ValidTo: end}
		for _, op := range ops {
			f.set(t, op, f.edge.ID, c.Decision{})
			f.reject("PUT", path, change, tag, 403, "forbidden")
			f.set(t, op, f.edge.ID, allow)
		}
		changed := allow
		changed.State = "new-policy"
		f.set(t, "link.delete", f.edge.ID, changed)
		f.reject("PUT", path, change, tag, 409, "authorization_changed")
		f.set(t, "link.delete", f.edge.ID, allow)
		hidden := allow
		hidden.RowFilter = &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("blocked")}
		for _, model := range []c.Definition{f.left, f.right} {
			f.set(t, "instance.read", model.ID, c.Decision{})
			f.reject("PUT", path, change, tag, 403, "forbidden")
			f.set(t, "instance.read", model.ID, hidden)
			f.reject("PUT", path, change, tag, 404, "not_found")
			f.set(t, "instance.read", model.ID, allow)
		}
		f.facts("out", body.SourceID, "", edge)
		f.checkEvents(1, 0, 0)

		// Correcting time must preserve properties outside the caller's scope.
		f.set(t, "link.create", f.edge.ID, restricted)
		f.set(t, "link.query", f.edge.ID, c.Decision{Allow: true, State: allow.State, LinkPropertyScope: true, ReadFields: []string{note}})
		visible := edge
		visible.Values = map[string]json.RawMessage{note: raw("visible")}
		updated := f.correct(visible, start, end)
		f.facts("out", body.SourceID, cut, updated)
		f.checkEvents(1, 1, 0)

		// A property edit also rotates the same ETag and must retain both bounds.
		edited := updated
		edited.Values = map[string]json.RawMessage{note: raw("edited")}
		var replaced c.LinkInstance
		h := f.request(t, "PUT", f.base+"/"+edge.ID+"/values", map[string]any{"values": edited.Values},
			map[string]string{"If-Match": strconv.Quote(updated.ETag)}, 200, &replaced)
		f.checkWrite(h, replaced, edited)
		f.reject("PUT", path, c.LinkValidityRequest{ValidFrom: start}, strconv.Quote(updated.ETag), 412, "precondition_failed")
		f.set(t, "link.query", f.edge.ID, allow)
		replaced.Values[secret] = body.Values[secret]
		f.facts("in", body.TargetID, "", replaced)
		f.checkEvents(1, 2, 0)
	})

	t.Run("Cardinality", func(t *testing.T) {
		for _, tc := range []struct {
			cardinality                    string
			restrictSource, restrictTarget bool
		}{
			{"1:1", true, true}, {"1:N", false, true}, {"N:1", true, false}, {"N:M", false, false},
		} {
			t.Run(tc.cardinality, func(t *testing.T) {
				f, body := setup(t, tc.cardinality)
				first := f.create(body)
				b, y := c.NewID(), c.NewID()
				f.add(t, f.left, b, "B", "other", nil)
				f.add(t, f.right, y, "Y", "other", nil)
				probe := func(source, target string, conflict bool) c.LinkInstance {
					t.Helper()
					next := c.LinkWriteRequest{SourceID: source, TargetID: target, ValidFrom: before, ValidTo: end}
					if conflict {
						f.reject("POST", f.base, next, "", 409, "link_interval_conflict", first.ID, first.ETag, start)
						next.ValidFrom = cut
					}
					return f.create(next)
				}
				ay := probe(body.SourceID, y, tc.restrictSource)
				bx := probe(b, body.TargetID, tc.restrictTarget)
				f.facts("out", body.SourceID, "", first, ay)
				f.facts("in", body.TargetID, "", first, bx)
				f.checkEvents(3, 0, 0)
			})
		}
	})

	t.Run("HiddenConflict", func(t *testing.T) {
		note := c.NewID()
		f, body := setup(t, "1:N", c.LinkProperty{ID: note, Name: "说明", DataType: "string"})
		body.Values = map[string]json.RawMessage{note: raw("private-note")}
		first := f.create(body)
		b := c.NewID()
		f.add(t, f.left, b, "B", "other", nil)
		onlyB := c.Decision{Allow: true, State: "limited", ReadFields: []string{"*"},
			RowFilter: &c.Expression{Op: "eq", Field: testFieldDept, Value: raw("other")}}
		f.set(t, "instance.read", f.left.ID, onlyB)
		f.set(t, "instance.query", f.left.ID, onlyB)
		f.facts("in", body.TargetID, "")
		hidden := []string{first.ID, first.ETag, first.SourceID, start, cut, "private-note"}
		probe := c.LinkWriteRequest{SourceID: b, TargetID: body.TargetID, ValidFrom: before}
		f.reject("POST", f.base, probe, "", 409, "link_interval_conflict", hidden...)
		probe.ValidFrom = cut
		second := f.create(probe)
		f.reject("PUT", f.base+"/"+second.ID+"/validity", c.LinkValidityRequest{ValidFrom: before},
			strconv.Quote(second.ETag), 409, "link_interval_conflict", hidden...)
		f.facts("in", body.TargetID, "", second)
		f.set(t, "instance.query", f.left.ID, c.Decision{Allow: true, State: "full", ReadFields: []string{"*"}})
		f.facts("in", body.TargetID, "", first, second)
		f.checkEvents(2, 0, 0)
	})

	t.Run("ConcurrentCreate", func(t *testing.T) {
		f, body := setup(t, "N:M")
		a := c.LinkInstance{LinkID: f.edge.ID, SourceID: body.SourceID, TargetID: body.TargetID, ValidFrom: start, ValidTo: cut}
		b := a
		b.ValidFrom, b.ValidTo = before, ""
		winner := f.race(a, b, 409, "link_interval_conflict")
		f.facts("out", body.SourceID, "", winner)
		f.checkEvents(1, 0, 0)
	})

	t.Run("ConcurrentCorrections", func(t *testing.T) {
		f, body := setup(t, "N:M")
		edge := f.create(body)
		a, b := edge, edge
		a.ValidTo, b.ValidTo = end, ""
		winner := f.race(a, b, 412, "precondition_failed")
		f.facts("in", body.TargetID, "", winner)
		f.checkEvents(1, 1, 0)
	})

	t.Run("ExpansionRacesCreate", func(t *testing.T) {
		f, body := setup(t, "1:N")
		first := f.create(body)
		expanded := first
		expanded.ValidTo = end
		next := c.LinkInstance{LinkID: f.edge.ID, SourceID: c.NewID(), TargetID: body.TargetID, ValidFrom: cut, ValidTo: end}
		f.add(t, f.left, next.SourceID, "B", "other", nil)
		winner := f.race(expanded, next, 409, "link_interval_conflict")
		if winner.ID == first.ID {
			f.facts("in", body.TargetID, "", winner)
			f.checkEvents(1, 1, 0)
		} else {
			f.facts("in", body.TargetID, "", first, winner)
			f.checkEvents(2, 0, 0)
		}
	})
}

// Issue both requests through the fixture's HTTP handler. Either may win, so
// check statuses and decode responses on the test goroutine after both return.
func (f managedValidityFixture) race(a, b c.LinkInstance, status int, code string) c.LinkInstance {
	f.t.Helper()
	p := c.Principal{TenantID: f.left.TenantID, Subject: "read-test"}
	ctx := platform.WithPrincipal(f.t.Context(), p)
	ctx = platform.WithSessionUser(ctx, c.User{TenantID: p.TenantID, ID: p.Subject, Enabled: true})
	attempts := [2]c.LinkInstance{a, b}
	var req [2]*http.Request
	var success [2]int
	for i, edge := range attempts {
		if edge.ID == "" {
			body := c.LinkWriteRequest{SourceID: edge.SourceID, TargetID: edge.TargetID, ValidFrom: edge.ValidFrom, ValidTo: edge.ValidTo}
			req[i] = httptest.NewRequestWithContext(ctx, "POST", f.base, bytes.NewReader(mustMutationJSON(f.t, body)))
			success[i] = 201
		} else {
			body := c.LinkValidityRequest{ValidFrom: edge.ValidFrom, ValidTo: edge.ValidTo}
			req[i] = httptest.NewRequestWithContext(ctx, "PUT", f.base+"/"+edge.ID+"/validity", bytes.NewReader(mustMutationJSON(f.t, body)))
			req[i].Header.Set("If-Match", strconv.Quote(edge.ETag))
			success[i] = 200
		}
		req[i].Header.Set("Content-Type", "application/json")
	}
	res := [2]*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range req {
		wg.Go(func() {
			<-start
			f.app.ServeHTTP(res[i], req[i])
		})
	}
	close(start)
	wg.Wait()
	for i, w := range res {
		other := res[1-i]
		if w.Code == success[i] && other.Code == status {
			if failure := mutationDecode[c.Error](f.t, other); failure.Code != code {
				f.t.Fatalf("losing operation got %q, want %q", failure.Code, code)
			}
			winner := mutationDecode[c.LinkInstance](f.t, w)
			f.checkWrite(w.Header(), winner, attempts[i])
			return winner
		}
	}
	f.t.Fatalf("expected one commit and one %d, got %d and %d", status, res[0].Code, res[1].Code)
	return c.LinkInstance{}
}
