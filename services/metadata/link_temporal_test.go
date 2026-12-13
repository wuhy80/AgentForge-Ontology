package metadata

import (
	c "github.com/wuhy80/AgentForge-Ontology/contracts"
	"testing"
)

func TestTemporalLinkPublishedStructureLocked(t *testing.T) {
	d := validLinkMappingDefinition()
	d.Link.StorageBinding = &c.LinkStorageBinding{Mode: "managed"}
	d.Link.Temporal = true
	if err := canonicalDefinition(&d, false); err != nil {
		t.Fatal(err)
	}
	next := cloneLinkDefinition(d)
	next.Name = "改名保留有效时间"
	if err := compatibleUpdate(d, next); err != nil {
		t.Fatal(err)
	}
	next.Link.Temporal = false
	if err := compatibleUpdate(d, next); err == nil {
		t.Fatal("published temporal setting was removed")
	}
	if err := compatibleUpdate(next, d); err == nil {
		t.Fatal("ordinary published relation enabled validity without migration")
	}
}
