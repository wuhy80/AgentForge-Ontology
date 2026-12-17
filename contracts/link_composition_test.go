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
