package contracts

import "encoding/json"

// DataWriteCapability bounds a callable's write plan. It grants no authority:
// every operation also requires the invoking user's current row/field rights.
type DataWriteCapability struct {
	FieldBindings map[string]string `json:"fieldBindings,omitempty"`
	SchemaID      string            `json:"schemaId,omitempty"`
	LinkID        string            `json:"linkId,omitempty"`
	Operations    []string          `json:"operations"`
}

func (d DataWriteCapability) TargetID() string {
	if d.LinkID != "" {
		return d.LinkID
	}
	return d.SchemaID
}

func (d DataWriteCapability) Allows(operation string) bool {
	return operation == "create" || operation == "delete" ||
		d.LinkID == "" && (operation == "update" || operation == "upsert")
}

func (c *Callable) AllowsDataWrite(schemaID, linkID, operation string) bool {
	if c == nil || c.SideEffects != "dataWrite" {
		return false
	}
	for _, grant := range c.DataWrite {
		if grant.SchemaID == schemaID && grant.LinkID == linkID && grant.Allows(operation) {
			for _, allowed := range grant.Operations {
				if allowed == operation {
					return true
				}
			}
		}
	}
	return false
}

func (c *Callable) AllowsLinkPlan(links []TransactionLinkCreate, deletes []TransactionLinkDelete) bool {
	for _, link := range links {
		if link.LinkID == "" || link.Values != nil || link.LinkETag != "" || link.ContextRef != nil || !c.AllowsDataWrite("", link.LinkID, "create") {
			return false
		}
	}
	for _, link := range deletes {
		if link.LinkID == "" || !c.AllowsDataWrite("", link.LinkID, "delete") {
			return false
		}
	}
	return true
}

// TransactionOperation is a logical mutation, never SQL. Conditions and values
// follow the eight schema write interfaces. A transaction contains 1..100 items.
// ValueRefs writes an earlier create/upsert result ID into a UUID property.
// References are keyed by stable field ID and cannot overlap Values or Match.
type TransactionOperation struct {
	SchemaID       string                                `json:"schemaId"`
	SchemaETag     string                                `json:"schemaEtag,omitempty"`
	Operation      string                                `json:"operation"`
	ClientKey      string                                `json:"clientKey"`
	ID             string                                `json:"id,omitempty"`
	IfMatch        string                                `json:"ifMatch,omitempty"`
	Match          *WriteMatch                           `json:"match,omitempty"`
	Values         map[string]json.RawMessage            `json:"values,omitempty"`
	ValueRefs      map[string]TransactionResultReference `json:"valueRefs,omitempty"`
	ConflictPolicy string                                `json:"conflictPolicy,omitempty"`
}

// TransactionResultReference exposes only the result ID, never row values,
// ETags, expressions or data outside this transaction. Forward refs are invalid.
type TransactionResultReference struct {
	ClientKey string `json:"clientKey"`
}

type WriteTransactionRequest struct {
	IdempotencyKey string                  `json:"idempotencyKey"`
	Operations     []TransactionOperation  `json:"operations"`
	Links          []TransactionLinkCreate `json:"links,omitempty"`
	LinkDeletes    []TransactionLinkDelete `json:"linkDeletes,omitempty"`
}

// TransactionEndpoint selects an existing UUID or a create/upsert result from
// Operations. Exactly one selector is required, in the Link's declared Schema.
type TransactionEndpoint struct {
	ID        string `json:"id,omitempty"`
	ClientKey string `json:"clientKey,omitempty"`
}

// TransactionLinkCreate creates a managed Link after all object mutations.
// Replacement uses explicit LinkDeletes and Links in the same transaction.
// Nonempty Values require the current Link definition ETag. These fields
// belong to public transactions only, not callable or CSV plans.
// ContextRef resolves a create/upsert operation in the declared context
// Schema after object writes. It is mutually exclusive with ContextID.
type TransactionLinkCreate struct {
	ContextRef *TransactionResultReference `json:"contextRef,omitempty"`
	LinkETag   string                      `json:"linkEtag,omitempty"`
	Values     map[string]json.RawMessage  `json:"values,omitempty"`
	ValidFrom  string                      `json:"validFrom,omitempty"`
	ValidTo    string                      `json:"validTo,omitempty"`
	ContextID  string                      `json:"contextId,omitempty"`
	LinkID     string                      `json:"linkId"`
	ClientKey  string                      `json:"clientKey"`
	Source     TransactionEndpoint         `json:"source"`
	Target     TransactionEndpoint         `json:"target"`
}

type TransactionLinkResult struct {
	ClientKey string       `json:"clientKey"`
	Instance  LinkInstance `json:"instance"`
}

// TransactionLinkDelete removes one known managed edge before object mutations.
// IfMatch is the quoted strong ETag returned when reading that edge.
type TransactionLinkDelete struct {
	ContextID string `json:"contextId,omitempty"`
	LinkID    string `json:"linkId"`
	ClientKey string `json:"clientKey"`
	ID        string `json:"id"`
	IfMatch   string `json:"ifMatch"`
}

// Status is committed or failed for durable receipts; not_found is only a
// lookup response and never proves an earlier request cannot still commit.
type WriteTransactionResult struct {
	Atomic            bool                    `json:"atomic"`
	Committed         bool                    `json:"committed"`
	Replayed          bool                    `json:"replayed,omitempty"`
	Status            string                  `json:"status"`
	Results           []WriteResult           `json:"results"`
	LinkResults       []TransactionLinkResult `json:"linkResults,omitempty"`
	LinkDeleteResults []TransactionLinkResult `json:"linkDeleteResults,omitempty"`
	Error             *Error                  `json:"error,omitempty"`
}

// ScriptExecutionResult is a private runner envelope. No credentials or live
// database handles enter the sandbox; Execution validates this plan then asks
// Data to commit it once, after validating the declared function output.
type ScriptExecutionResult struct {
	Output      map[string]json.RawMessage `json:"output"`
	Operations  []TransactionOperation     `json:"operations"`
	Links       []TransactionLinkCreate    `json:"links,omitempty"`
	LinkDeletes []TransactionLinkDelete    `json:"linkDeletes,omitempty"`
}

// ExecutionTransactionRequest is confined to an authenticated internal route.
// Data revalidates the original session, current definitions and capabilities;
// the service credential by itself never authorizes business writes.
type ExecutionTransactionRequest struct {
	Session              SessionCheck               `json:"session"`
	InvocationID         string                     `json:"invocationId"`
	DefinitionID         string                     `json:"definitionId"`
	DefinitionDigest     string                     `json:"definitionDigest"`
	ImplementationID     string                     `json:"implementationId"`
	ImplementationDigest string                     `json:"implementationDigest"`
	Lookup               bool                       `json:"lookup,omitempty"`
	Transaction          WriteTransactionRequest    `json:"transaction"`
	RecordRead           *ExecutionRecordWriteGuard `json:"recordRead,omitempty"`

	// Browser recovery of a job checks the original admission as well as the live browser session.
	JobSessionFingerprint string `json:"jobSessionFingerprint,omitempty"`
}

type ExecutionRecordWriteGuard struct {
	InstanceID    string `json:"instanceId"`
	ETag          string `json:"etag"`
	Authorization string `json:"authorization"`
}
