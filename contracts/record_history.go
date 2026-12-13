package contracts

import "encoding/json"

const (
	MaxRecordHistoryPage      = 20
	MaxRecordHistoryReadBytes = 32 << 20

	RecordHistoryCreate  = "create"
	RecordHistoryUpdate  = "update"
	RecordHistoryDelete  = "delete"
	RecordHistoryRestore = "restore"
)

// RecordHistoryEntry exposes only a permission-filtered revision summary.
// ChangedFieldIDs uses current stable field IDs, never physical column names.
type RecordHistoryEntry struct {
	ID              string   `json:"id"`
	Operation       string   `json:"operation"`
	ActorID         string   `json:"actorId"`
	CreatedAt       string   `json:"createdAt"`
	ChangedFieldIDs []string `json:"changedFieldIds"`
	RestoredFrom    string   `json:"restoredFrom,omitempty"`
}

type RecordHistoryPage struct {
	Data        []RecordHistoryEntry `json:"data"`
	HasMore     bool                 `json:"hasMore"`
	NextCursor  string               `json:"nextCursor,omitempty"`
	CurrentETag string               `json:"currentEtag,omitempty"`
	Deleted     bool                 `json:"deleted"`
}

// Missing before/after keys mean the field did not exist in that snapshot;
// an explicit JSON null remains distinguishable from a missing key.
type RecordHistoryFieldChange struct {
	FieldID    string          `json:"fieldId"`
	Before     json.RawMessage `json:"before,omitempty"`
	After      json.RawMessage `json:"after,omitempty"`
	Restorable bool            `json:"restorable,omitempty"`
}

type RecordHistoryDetail struct {
	Entry          RecordHistoryEntry         `json:"entry"`
	Fields         []Property                 `json:"fields"`
	Changes        []RecordHistoryFieldChange `json:"changes"`
	RestoreChanges []RecordHistoryFieldChange `json:"restoreChanges"`
	CurrentETag    string                     `json:"currentEtag,omitempty"`
	Deleted        bool                       `json:"deleted"`
}

type RecordHistoryRestoreRequest struct {
	FieldIDs       []string `json:"fieldIds"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

type RecordHistoryRestoreResult struct {
	Instance           Instance `json:"instance"`
	RestoredRevisionID string   `json:"restoredRevisionId"`
	Recreated          bool     `json:"recreated"`
	Replayed           bool     `json:"replayed,omitempty"`
}
