package contracts

// CSVImportRequest contains CSV rows already converted to stable-ID create operations.
// Each chunk commits independently. The request header carries the job UUID.
type CSVImportRequest struct {
	SchemaID    string                    `json:"schemaId"`
	ETag        string                    `json:"schemaEtag"`
	Chunks      [][]TransactionOperation  `json:"chunks"`
	MultiSource bool                      `json:"multiSource,omitempty"`
	Links       [][]TransactionLinkCreate `json:"links,omitempty"`
}

type CSVImportCorrection struct {
	Revision       int                      `json:"revision"`
	Chunk          []TransactionOperation   `json:"chunk,omitempty"`
	SkipClientKeys []string                 `json:"skipClientKeys,omitempty"`
	Links          *[]TransactionLinkCreate `json:"links,omitempty"`
}

// CSVImportPause changes only scheduling. Its revision is independent of
// failed-chunk corrections and their source receipt keys.
type CSVImportPause struct {
	Paused          bool `json:"paused"`
	ControlRevision int  `json:"controlRevision"`
}

// CSVImportFieldReplacement rewrites only remaining chunks of a paused import.
// Source values stay inside Data; the owner selects stable field IDs.
type CSVImportFieldReplacement struct {
	SchemaID        string `json:"schemaId"`
	SchemaETag      string `json:"schemaEtag"`
	FromFieldID     string `json:"fromFieldId"`
	ToFieldID       string `json:"toFieldId"`
	Revision        *int   `json:"revision"`
	ControlRevision *int   `json:"controlRevision"`
}

type CSVImportSkippedRow struct {
	Chunk     int    `json:"chunk"` // One-based original chunk number.
	ClientKey string `json:"clientKey"`
}

// CSVImportStatus is scoped to the submitting tenant and user.
type CSVImportStatus struct {
	ID              string                `json:"id"`
	Status          string                `json:"status"`
	Completed       int                   `json:"completedChunks"`
	Total           int                   `json:"totalChunks"`
	Revision        int                   `json:"revision"`
	ControlRevision int                   `json:"controlRevision"`
	Error           *Error                `json:"error,omitempty"`
	SkippedRows     int                   `json:"skippedRows,omitempty"`
	Skipped         []CSVImportSkippedRow `json:"skipped,omitempty"` // Omitted on list responses.
}

type CSVImportSummary struct {
	CSVImportStatus
	SchemaID string `json:"schemaId"`
}

type CSVImportRepair struct {
	SchemaID    string                  `json:"schemaId"`
	ETag        string                  `json:"schemaEtag"`
	Revision    int                     `json:"revision"`
	ClientKeys  []string                `json:"clientKeys"`
	CanSkipRows bool                    `json:"canSkipRows,omitempty"`
	Links       []TransactionLinkCreate `json:"links,omitempty"`
}
