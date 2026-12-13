package contracts

type SearchRequest struct {
	Text       string   `json:"text"`
	SchemaIDs  []string `json:"schemaIds"`
	CategoryID string   `json:"categoryId,omitempty"`
	Limit      int      `json:"limit"`
	Cursor     string   `json:"cursor,omitempty"`
}
type SearchFragment struct {
	Text  string `json:"text"`
	Match bool   `json:"match"`
}
type SearchFieldHit struct {
	FieldID   string           `json:"fieldId"`
	Name      string           `json:"name"`
	Fragments []SearchFragment `json:"fragments"`
}
type SearchHit struct {
	SchemaID   string           `json:"schemaId"`
	SchemaName string           `json:"schemaName"`
	ID         string           `json:"id"`
	Fields     []SearchFieldHit `json:"fields"`
}
type SearchResult struct {
	Data       []SearchHit `json:"data"`
	HasMore    bool        `json:"hasMore"`
	NextCursor string      `json:"nextCursor,omitempty"`
}
