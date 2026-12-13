package contracts

import "encoding/json"

const MaxOrderedLinkMembers = 1000

type LinkOrderItem struct {
	LinkInstance
	PreviousEdgeID string `json:"previousEdgeId,omitempty"`
	NextEdgeID     string `json:"nextEdgeId,omitempty"`
}
type LinkOrderPage struct {
	ReadableFields []string        `json:"readableFields"`
	Data           []LinkOrderItem `json:"data"`
	ETag           string          `json:"etag"`
	Complete       bool            `json:"complete"`
	HasMore        bool            `json:"hasMore"`
	NextCursor     string          `json:"nextCursor,omitempty"`
}
type LinkOrderChange struct {
	SourceID string                     `json:"sourceId"`
	EdgeID   string                     `json:"edgeId,omitempty"`
	TargetID string                     `json:"targetId,omitempty"`
	BeforeID string                     `json:"beforeId,omitempty"`
	AfterID  string                     `json:"afterId,omitempty"`
	Values   map[string]json.RawMessage `json:"values,omitempty"`
}
type LinkOrderResult struct {
	ETag     string       `json:"etag"`
	Instance LinkInstance `json:"instance"`
}
