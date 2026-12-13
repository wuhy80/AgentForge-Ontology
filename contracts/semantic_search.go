package contracts

// SemanticSearchRequest explicitly selects vector or hybrid retrieval. A failed
// model call never falls back to keyword search.
type SemanticSearchRequest struct {
	Text       string   `json:"text"`
	SchemaIDs  []string `json:"schemaIds"`
	CategoryID string   `json:"categoryId,omitempty"`
	Limit      int      `json:"limit"`
	Mode       string   `json:"mode"`
}

// SemanticHit identifies one current authorized evidence chunk. ETag belongs to
// the concrete record; a citation is not permission to read that record later.
type SemanticHit struct {
	ID         string  `json:"id"`
	SchemaID   string  `json:"schemaId"`
	SchemaName string  `json:"schemaName"`
	RecordID   string  `json:"recordId"`
	RecordETag string  `json:"recordEtag"`
	FieldID    string  `json:"fieldId"`
	FieldName  string  `json:"fieldName"`
	ChunkIndex int     `json:"chunkIndex"`
	Text       string  `json:"text"`
	Score      float64 `json:"score"`
}

type SemanticSearchResult struct {
	Data    []SemanticHit `json:"data"`
	Mode    string        `json:"mode"`
	HasMore bool          `json:"hasMore"`
}

type KnowledgeAnswer struct {
	Answer       string        `json:"answer"`
	Citations    []SemanticHit `json:"citations"`
	Insufficient bool          `json:"insufficient"`
}

type SemanticIndexResult struct {
	SchemaID      string `json:"schemaId"`
	IndexedChunks int    `json:"indexedChunks"`
	Scope         string `json:"scope"`
}
