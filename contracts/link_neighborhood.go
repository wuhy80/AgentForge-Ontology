package contracts

type LinkNeighborhoodNode struct {
	ID    string `json:"id"`
	Depth int    `json:"depth"`
}

type LinkNeighborhoodEdge struct {
	SourceID string `json:"sourceId"`
	TargetID string `json:"targetId"`
}

type LinkNeighborhood struct {
	Nodes     []LinkNeighborhoodNode `json:"nodes"`
	Edges     []LinkNeighborhoodEdge `json:"edges"`
	Truncated bool                   `json:"truncated"`
}
