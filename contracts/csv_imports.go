package contracts

// CSVImportRequest contains CSV rows already converted to stable-ID create operations.
// Each chunk commits independently. The request header carries the job UUID.
type CSVImportRequest struct {
	SchemaID string                   `json:"schemaId"`
	ETag     string                   `json:"schemaEtag"`
	Chunks   [][]TransactionOperation `json:"chunks"`
}

type CSVImportCorrection struct {
	Revision int                    `json:"revision"`
	Chunk    []TransactionOperation `json:"chunk"`
}

// CSVImportStatus is scoped to the submitting tenant and user.
type CSVImportStatus struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Completed int    `json:"completedChunks"`
	Total     int    `json:"totalChunks"`
	Revision  int    `json:"revision"`
	Error     *Error `json:"error,omitempty"`
}

type CSVImportSummary struct {
	CSVImportStatus
	SchemaID string `json:"schemaId"`
}

type CSVImportRepair struct {
	SchemaID   string   `json:"schemaId"`
	ETag       string   `json:"schemaEtag"`
	Revision   int      `json:"revision"`
	ClientKeys []string `json:"clientKeys"`
}
