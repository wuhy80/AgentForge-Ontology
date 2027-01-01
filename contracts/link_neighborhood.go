package contracts

const MaxNeighborhoodLinks = 4

type LinkNeighborhoodNode struct {
	SchemaID string `json:"schemaId,omitempty"`
	ID       string `json:"id"`
	Depth    int    `json:"depth"`
}

type LinkNeighborhoodEdge struct {
	LinkID   string `json:"linkId,omitempty"`
	SourceID string `json:"sourceId"`
	TargetID string `json:"targetId"`
}

type LinkNeighborhood struct {
	PathStatus string                 `json:"pathStatus,omitempty"`
	Nodes      []LinkNeighborhoodNode `json:"nodes"`
	Edges      []LinkNeighborhoodEdge `json:"edges"`
	Truncated  bool                   `json:"truncated"`
}
