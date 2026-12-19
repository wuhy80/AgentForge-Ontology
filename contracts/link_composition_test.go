package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLinkComposition(t *testing.T) {
	link := Link{SourceSchemaID: NewID(), TargetSchemaID: NewID(), Cardinality: "1:N", OnDelete: "restrict", StorageBinding: &LinkStorageBinding{Mode: "managed"}}
	body, _ := json.Marshal(link)
	if strings.Contains(string(body), "composition") {
		t.Fatal("existing link digest would change")
	}
	link.Composition = true
	for _, cardinality := range []string{"1:N", "1:1"} {
		link.Cardinality = cardinality
		if err := ValidateLinkTopology(&link); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []func(*Link){
		func(l *Link) { l.Cardinality = "N:M" }, func(l *Link) { l.Cardinality = "N:1" },
		func(l *Link) { l.OnDelete = "cascade" }, func(l *Link) { l.StorageBinding = nil },
		func(l *Link) { l.StorageBinding = &LinkStorageBinding{Mode: "junction"} },
		func(l *Link) { l.Ordered = true }, func(l *Link) { l.Temporal = true },
		func(l *Link) { l.ContextSchemaID = NewID() }, func(l *Link) { l.Topology = "tree"; l.TargetSchemaID = l.SourceSchemaID },
	} {
		invalid := link
		change(&invalid)
		if ValidateLinkTopology(&invalid) == nil {
			t.Fatalf("accepted invalid composition: %+v", invalid)
		}
	}
}

func TestLinkRequiredOwnerWireCompatibility(t *testing.T) {
	const old = `{"composition":true,"sourceSchemaId":"whole","targetSchemaId":"part","forwardName":"部件","reverseName":"整体","cardinality":"1:N","onDelete":"restrict","storageBinding":{"mode":"managed"}}`
	for _, raw := range []string{old, strings.Replace(old, `"composition":true`, `"composition":true,"requiredOwner":false`, 1)} {
		var link Link
		if err := json.Unmarshal([]byte(raw), &link); err != nil || link.RequiredOwner {
			t.Fatalf("optional ownership changed: %+v, %v", link, err)
		}
		if body, err := json.Marshal(link); err != nil || string(body) != old {
			t.Fatalf("legacy composition signature changed: %s, %v", body, err)
		}
	}
	var link Link
	if err := json.Unmarshal([]byte(old), &link); err != nil {
		t.Fatal(err)
	}
	link.RequiredOwner = true
	body, err := json.Marshal(link)
	if err != nil || !strings.Contains(string(body), `"requiredOwner":true`) {
		t.Fatalf("required declaration missing: %s, %v", body, err)
	}
	var decoded Link
	if err := json.Unmarshal(body, &decoded); err != nil || !decoded.RequiredOwner {
		t.Fatalf("required declaration lost: %+v, %v", decoded, err)
	}
	for _, cardinality := range []string{"1:N", "1:1"} {
		decoded.Cardinality = cardinality
		if err := ValidateLinkTopology(&decoded); err != nil {
			t.Fatal(err)
		}
	}
	decoded.Composition = false
	if err := ValidateLinkTopology(&decoded); err == nil {
		t.Fatal("accepted requiredOwner on a non-composition Link")
	}
	decoded.Composition = true
	decoded.StorageBinding.Mode = "junction"
	if err := ValidateLinkTopology(&decoded); err == nil {
		t.Fatal("accepted requiredOwner on a non-managed Link")
	}
}

func TestCompositionRootsReachable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		parts    map[string][]string
		required map[string]bool
		ok       bool
	}{
		{"empty", nil, nil, true},
		{"missing part model", nil, map[string]bool{"A": true}, false},
		{"optional flag", nil, map[string]bool{"A": false}, true},
		{"multiple entry paths", map[string][]string{"A": {"A"}, "B": {"A", "A"}}, map[string]bool{"A": true, "B": false}, true},
		{"optional self", map[string][]string{"A": {"A"}}, nil, true},
		{"required self", map[string][]string{"A": {"A"}}, map[string]bool{"A": true}, false},
		{"unrelated root", map[string][]string{"A": {"B"}, "B": {"A"}, "C": {"D"}}, map[string]bool{"A": true, "B": true}, false},
		{"optional entry to cycle", map[string][]string{"A": {"B"}, "B": {"A"}, "C": {"B"}}, map[string]bool{"A": true, "B": true}, true},
		{"root path removed", map[string][]string{"A": {"B"}, "B": {"A"}}, map[string]bool{"A": true, "B": true}, false},
		{"one declaration disabled", map[string][]string{"A": {"B"}}, map[string]bool{"B": true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CompositionRootsReachable(tc.parts, tc.required); got != tc.ok {
				t.Fatalf("reachable = %v, want %v", got, tc.ok)
			}
		})
	}
}
