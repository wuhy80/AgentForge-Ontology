package contracts

// The final atomic transaction must fit all retained objects and their
// incoming edges. The optional first transaction deletes an equal number
// of objects and edges. It must always leave a connected tree with its root.
const (
	MaxCascadeAtomicObjects    = (MaxBulkWriteItems + 1) / 2
	MaxCascadeBatchTreeObjects = MaxCascadeAtomicObjects + MaxBulkWriteItems/2
)

// CascadeDeleteNode identifies an object and its incoming composition edge.
// The root has depth zero and no parent or incoming edge.
type CascadeDeleteNode struct {
	SchemaID       string `json:"schemaId"`
	ID             string `json:"id"`
	ParentID       string `json:"parentId,omitempty"`
	ParentSchemaID string `json:"parentSchemaId,omitempty"`
	LinkID         string `json:"linkId,omitempty"`
	EdgeID         string `json:"edgeId,omitempty"`
	Depth          int    `json:"depth"`
}

// Objects are in breadth-first order. ExpiresAt is an RFC3339 timestamp.
// The five-minute confirmation is sensitive and must never be logged.
type CascadeDeletePreview struct {
	ObjectCount  int                 `json:"objectCount"`
	LinkCount    int                 `json:"linkCount"`
	MaxDepth     int                 `json:"maxDepth"`
	Objects      []CascadeDeleteNode `json:"objects"`
	Confirmation string              `json:"confirmation"`
	ExpiresAt    string              `json:"expiresAt"`
	// Present only for explicit batch previews. The suffix of Objects and
	// its incoming edges form this batch. No other deletion is authorized.
	BatchObjectCount int `json:"batchObjectCount,omitempty"`
	BatchLinkCount   int `json:"batchLinkCount,omitempty"`
}

// CascadeDeleteRequest is shared by execution and status lookup. Lookup
// remains read-only even after confirmation expires.
type CascadeDeleteRequest struct {
	IdempotencyKey string `json:"idempotencyKey"`
	Confirmation   string `json:"confirmation"`
}

// Status is committed, failed, or (for lookup only) not_found. Counts are
// meaningful only for committed operations.
type CascadeDeleteResult struct {
	Status      string `json:"status"`
	Committed   bool   `json:"committed"`
	Replayed    bool   `json:"replayed"`
	ObjectCount int    `json:"objectCount,omitempty"`
	LinkCount   int    `json:"linkCount,omitempty"`
	// Historical count at commit, not a promise about the current tree.
	RemainingObjectCount int    `json:"remainingObjectCount,omitempty"`
	Error                *Error `json:"error,omitempty"`
}
