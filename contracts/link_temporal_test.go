package contracts

import "testing"

func TestLinkTemporalIntervals(t *testing.T) {
	from, to, err := NormalizeLinkValidity(true, "2026-12-13T08:00:00+08:00", "2026-12-13T00:00:00.000001Z")
	if err != nil || from != "2026-12-13T00:00:00.000000Z" || to != "2026-12-13T00:00:00.000001Z" {
		t.Fatalf("exact interval: %s %s %v", from, to, err)
	}
	for _, pair := range [][2]string{{"", ""}, {"2026-12-13T00:00:00", ""}, {"2026-02-30T00:00:00Z", ""}, {"2026-12-13T00:00:00.0000001Z", ""}, {"2026-12-13T00:00:00Z", "2026-12-13T00:00:00Z"}, {"2026-12-13T00:00:00Z", "2026-12-12T00:00:00Z"}} {
		if _, _, err := NormalizeLinkValidity(true, pair[0], pair[1]); err == nil {
			t.Fatalf("accepted invalid interval %+v", pair)
		}
	}
	if _, _, err := NormalizeLinkValidity(true, "2026-12-13T00:00:00Z", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NormalizeLinkValidity(false, "2026-12-13T00:00:00Z", ""); err == nil {
		t.Fatal("ordinary link accepted validity")
	}
	for _, link := range []Link{{Temporal: true}, {Temporal: true, Ordered: true, StorageBinding: &LinkStorageBinding{Mode: "managed"}}, {Temporal: true, Topology: "tree", StorageBinding: &LinkStorageBinding{Mode: "managed"}}, {Temporal: true, ContextSchemaID: "context", StorageBinding: &LinkStorageBinding{Mode: "managed"}}, {Temporal: true, StorageBinding: &LinkStorageBinding{Mode: "junction"}}} {
		if ValidateLinkTopology(&link) == nil {
			t.Fatal("unsupported temporal combination accepted")
		}
	}
	if err := ValidateLinkTopology(&Link{Temporal: true, StorageBinding: &LinkStorageBinding{Mode: "managed"}}); err != nil {
		t.Fatal(err)
	}
}
