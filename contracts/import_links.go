package contracts

import "encoding/json"

// ImportMatchRequest resolves business values to existing stable identities.
// A match is a read-time choice, not an authorization token or a write promise.
type ImportMatchRequest struct {
	FieldID string            `json:"fieldId"`
	Values  []json.RawMessage `json:"values"`
}

type ImportMatch struct {
	Index  int    `json:"index"`
	Status string `json:"status"`
	ID     string `json:"id,omitempty"`
}

type ImportMatchResult struct {
	SchemaID string        `json:"schemaId"`
	FieldID  string        `json:"fieldId"`
	Matches  []ImportMatch `json:"matches"`
}
