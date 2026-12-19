package integration_test

import (
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

// No edge is currently valid. A default-time traversal would lose all three.
func seedGraphIntervals(t *testing.T, site graphSite, link, source, target string) map[string]c.LinkValidityRequest {
	t.Helper()
	original := map[string]c.LinkValidityRequest{}
	for _, interval := range []c.LinkValidityRequest{
		{ValidFrom: "2000-03-01T07:59:59.999999+08:00", ValidTo: "2000-03-01T00:00:00Z"},
		{ValidFrom: "2000-03-01T00:00:00Z", ValidTo: "2001-01-01T00:00:00.123456Z"},
		{ValidFrom: "2090-12-31T00:00:00.000001Z"},
	} {
		var edge c.LinkInstance
		site.admin.request("POST", site.data.URL+"/data/links/"+link+"/instances",
			c.LinkWriteRequest{SourceID: source, TargetID: target, ValidFrom: interval.ValidFrom, ValidTo: interval.ValidTo}, nil, 201, &edge)
		from, to, err := c.NormalizeLinkValidity(true, interval.ValidFrom, interval.ValidTo)
		if err != nil || edge.ID == "" || edge.ValidFrom != from || edge.ValidTo != to {
			t.Fatal("invalid source interval normalization")
		}
		original[edge.ID] = c.LinkValidityRequest{ValidFrom: from, ValidTo: to}
	}
	if len(original) != 3 {
		t.Fatal("source intervals collapsed into one edge")
	}
	return original
}

func checkGraphIntervals(t *testing.T, site graphSite, link, source, target string, original map[string]c.LinkValidityRequest) {
	t.Helper()
	var page struct {
		Data    []c.LinkInstance
		HasMore bool
		AsOf    string
	}
	site.admin.request("GET", site.data.URL+"/data/links/"+link+"/instances?direction=out&allIntervals=true&limit=10&instanceId="+source, nil, nil, 200, &page)
	if len(page.Data) != len(original) || page.HasMore || page.AsOf != "" {
		t.Fatal("missing or duplicate interval after replay")
	}
	expected := map[c.LinkValidityRequest]bool{}
	for _, interval := range original {
		expected[interval] = true
	}
	seen := map[string]bool{}
	for _, edge := range page.Data {
		key := c.LinkValidityRequest{ValidFrom: edge.ValidFrom, ValidTo: edge.ValidTo}
		if _, reused := original[edge.ID]; reused || edge.ID == "" || seen[edge.ID] || !expected[key] ||
			edge.LinkID != link || edge.SourceID != source || edge.TargetID != target {
			t.Fatal("temporal edge identity, endpoint or exact interval mismatch")
		}
		seen[edge.ID] = true
		delete(expected, key)
	}
}
