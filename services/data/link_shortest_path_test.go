package data

import (
	"fmt"
	"testing"

	c "github.com/wuhy80/AgentForge-Ontology/contracts"
)

func TestShortestVisiblePath(t *testing.T) {
	edges := []c.LinkNeighborhoodEdge{
		{LinkID: "a", SourceID: "start", TargetID: "long"},
		{LinkID: "a", SourceID: "long", TargetID: "middle"},
		{LinkID: "a", SourceID: "middle", TargetID: "end"},
		{LinkID: "b", SourceID: "start", TargetID: "short"},
		{LinkID: "c", SourceID: "start", TargetID: "short"},
		{LinkID: "b", SourceID: "short", TargetID: "end"},
		{LinkID: "c", SourceID: "end", TargetID: "start"},
	}
	for _, direction := range []string{"out", "in"} {
		start, end := "start", "end"
		if direction == "in" {
			start, end = end, start
		}
		path := shortestVisiblePath(edges, start, end, direction, 3)
		assertNeighborhoodPath(t, path, "found", direction, start, "short", end)
		for _, edge := range path.Edges {
			if edge.LinkID != "b" {
				t.Fatal("parallel edge replaced the first shortest predecessor")
			}
		}
		assertNeighborhoodPath(t, shortestVisiblePath(edges, start, end, direction, 1), "depth_limit", direction, start)
		assertNeighborhoodPath(t, shortestVisiblePath(edges, start, "missing", direction, 3), "unreachable", direction, start)
		assertNeighborhoodPath(t, shortestVisiblePath(edges, start, start, direction, 1), "found", direction, start)
	}
}

func TestShortestVisiblePathWideFrontier(t *testing.T) {
	edges := make([]c.LinkNeighborhoodEdge, maxTopologyEdges)
	for i := range edges {
		edges[i] = c.LinkNeighborhoodEdge{SourceID: "start", TargetID: fmt.Sprint(i)}
	}
	last := edges[len(edges)-1].TargetID
	assertNeighborhoodPath(t, shortestVisiblePath(edges, "start", last, "out", 1), "found", "out", "start", last)
	// A full last layer with no unseen successor is conclusive even at depth 1.
	assertNeighborhoodPath(t, shortestVisiblePath(edges, "start", "missing", "out", 1), "unreachable", "out", "start")
}
