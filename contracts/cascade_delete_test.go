package contracts

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestLinkCascadeDeleteParts(t *testing.T) {
	const legacy = `{"composition":true,"requiredOwner":true,"sourceSchemaId":"whole","targetSchemaId":"part","forwardName":"部件","reverseName":"整体","cardinality":"1:N","onDelete":"restrict","storageBinding":{"mode":"managed"}}`
	var link Link
	if err := json.Unmarshal([]byte(legacy), &link); err != nil || link.CascadeDeleteParts {
		t.Fatal("legacy compositions must default to restrict")
	}
	if raw, err := json.Marshal(link); err != nil || string(raw) != legacy {
		t.Fatal("legacy required-owner signature changed")
	}
	link.CascadeDeleteParts = true
	if raw, err := json.Marshal(link); err != nil || !strings.Contains(string(raw), `"cascadeDeleteParts":true`) {
		t.Fatal("cascade declaration missing from Link JSON")
	}
	for _, required := range []bool{true, false} {
		link.RequiredOwner = required
		for _, cardinality := range []string{"1:1", "1:N"} {
			link.Cardinality = cardinality
			if err := ValidateLinkTopology(&link); err != nil || link.OnDelete != "restrict" {
				t.Fatalf("explicit cascade must preserve restrict: %v", err)
			}
		}
	}
	for _, change := range []func(*Link){
		func(l *Link) { l.Composition = false },
		func(l *Link) { l.StorageBinding = nil },
		func(l *Link) { l.StorageBinding = &LinkStorageBinding{Mode: "junction"} },
		func(l *Link) { l.OnDelete = "cascade" },
		func(l *Link) { l.Cardinality = "N:M" },
		func(l *Link) { l.Temporal = true },
	} {
		invalid := link
		change(&invalid)
		if ValidateLinkTopology(&invalid) == nil {
			t.Fatalf("accepted invalid explicit cascade: %+v", invalid)
		}
	}
}

func TestCascadeDeleteWire(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{"preview", CascadeDeletePreview{
			ObjectCount: 2, LinkCount: 1, MaxDepth: 1,
			Objects: []CascadeDeleteNode{
				{SchemaID: "a", ID: "root"},
				{SchemaID: "b", ID: "part", ParentID: "root", ParentSchemaID: "a", LinkID: "link", EdgeID: "edge", Depth: 1},
			},
			Confirmation: "synthetic", ExpiresAt: "2026-12-19T01:05:00Z",
		}, `{"objectCount":2,"linkCount":1,"maxDepth":1,"objects":[{"schemaId":"a","id":"root","depth":0},{"schemaId":"b","id":"part","parentId":"root","parentSchemaId":"a","linkId":"link","edgeId":"edge","depth":1}],"confirmation":"synthetic","expiresAt":"2026-12-19T01:05:00Z"}`},
		{"request", CascadeDeleteRequest{IdempotencyKey: "key", Confirmation: "synthetic"},
			`{"idempotencyKey":"key","confirmation":"synthetic"}`},
		{"committed", CascadeDeleteResult{Status: "committed", Committed: true, Replayed: true, ObjectCount: 2, LinkCount: 1},
			`{"status":"committed","committed":true,"replayed":true,"objectCount":2,"linkCount":1}`},
		{"failed", CascadeDeleteResult{Status: "failed", Error: &Error{Code: "conflict", Message: "冲突"}},
			`{"status":"failed","committed":false,"replayed":false,"error":{"code":"conflict","message":"冲突"}}`},
		{"not_found", CascadeDeleteResult{Status: "not_found"},
			`{"status":"not_found","committed":false,"replayed":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.value)
			var got, want any
			if err != nil || json.Unmarshal(raw, &got) != nil || json.Unmarshal([]byte(tc.want), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("unexpected cascade wire representation")
			}
		})
	}
}
