package data

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"github.com/wuhy80/AgentForge-Ontology/libs/platform"
)

func TestEdgeValueTypes(t *testing.T) {
	field := c.LinkProperty{ID: c.NewID(), Name: "数量", DataType: "int64"}
	link := &c.Link{Properties: []c.LinkProperty{field}, StorageBinding: &c.LinkStorageBinding{Mode: "managed"}}
	if c.ValidateLinkProperties(link) != nil {
		t.Fatal("valid property rejected")
	}
	for _, bad := range []string{"1", "null", `"9223372036854775808"`} {
		if validateEdgeValues(link, map[string]json.RawMessage{field.ID: json.RawMessage(bad)}) == nil {
			t.Fatal("invalid integer accepted")
		}
	}
	link.Properties = append(link.Properties, field)
	if c.ValidateLinkProperties(link) == nil {
		t.Fatal("duplicate accepted")
	}
	link.Properties = link.Properties[:1]
	link.StorageBinding.Mode = "junction"
	if c.ValidateLinkProperties(link) == nil {
		t.Fatal("mapped property accepted")
	}
}

func TestMySQLManagedLinkValues(t *testing.T) {
	f := newTransactionFixture(t)
	id := c.NewID()
	link := f.addLinkDefinition(t, "N:M", "dag", c.LinkProperty{ID: id, Name: "数量", DataType: "decimal"})
	a, b := f.create("ROOT"), f.create("CHILD")
	base := "/data/links/" + link.Definition.ID + "/instances"
	request := func(method, path string, body any, tag string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, base+path, bytes.NewReader(mustMutationJSON(t, body)))
		r = r.WithContext(platform.WithPrincipal(r.Context(), f.p))
		if tag != "" {
			r.Header.Set("If-Match", tag)
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s expected %d got %d %s", method, status, w.Code, w.Body)
		}
		return w
	}
	const amount = "9007199254740993.001"
	values := map[string]string{id: amount}
	create := map[string]any{"sourceId": a.ID, "targetId": b.ID, "values": values}
	first := request("POST", "", create, "", 201)
	edge := mutationDecode[c.LinkInstance](t, first)
	check := func(expected string) {
		t.Helper()
		for _, path := range []string{"?limit=10&direction=out&instanceId=" + a.ID, "?limit=10&direction=in&instanceId=" + b.ID} {
			list := mutationDecode[struct {
				Data []c.LinkInstance `json:"data"`
			}](t, request("GET", path, nil, "", 200))
			if len(list.Data) != 1 || string(list.Data[0].Values[id]) != expected {
				t.Fatal("unexpected edge values")
			}
		}
	}
	check(`"` + amount + `"`)
	path := "/" + edge.ID + "/values"
	tag := first.Header().Get("ETag")
	body := map[string]any{"values": map[string]string{}}
	request("PUT", path, body, "", 428)
	request("PUT", path, map[string]any{"values": map[string]string{c.NewID(): "1"}}, tag, 422)
	request("PUT", path, map[string]any{}, tag, 422)
	updated := request("PUT", path, body, tag, 200)
	request("PUT", path, body, tag, 412)
	check("")
	values[id] = "1.5"
	last := request("PUT", path, map[string]any{"values": values}, updated.Header().Get("ETag"), 200)
	check(`"1.5"`)
	for _, op := range []string{"link.create", "link.delete"} {
		f.mu.Lock()
		previous, ok := f.policy[op]
		f.policy[op] = c.Decision{Allow: false, State: "mutation-policy-1"}
		f.mu.Unlock()
		request("PUT", path, body, last.Header().Get("ETag"), 403)
		f.mu.Lock()
		if ok {
			f.policy[op] = previous
		} else {
			delete(f.policy, op)
		}
		f.mu.Unlock()
		check(`"1.5"`)
	}
}
