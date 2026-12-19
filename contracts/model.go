// Package contracts contains versioned wire contracts, not service repositories.
package contracts

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

type Kind string

const (
	KindSchema   Kind = "schema"
	KindEnum     Kind = "enum"
	KindLink     Kind = "link"
	KindAction   Kind = "action"
	KindFunction Kind = "function"
)

type Definition struct {
	ID          string    `json:"id"`
	TenantID    string    `json:"tenantId"`
	CategoryID  string    `json:"categoryId"`
	GroupID     string    `json:"groupId"`
	Kind        Kind      `json:"kind"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Schema      *Schema   `json:"schema,omitempty"`
	Enum        *Enum     `json:"enum,omitempty"`
	Link        *Link     `json:"link,omitempty"`
	Action      *Callable `json:"action,omitempty"`
	Function    *Callable `json:"function,omitempty"`
}

type Schema struct {
	BaseSchemaRef          *SchemaReference        `json:"baseSchemaRef,omitempty"`
	Abstract               bool                    `json:"abstract,omitempty"`
	AncestorIDs            []string                `json:"ancestorIds,omitempty"`
	DroppedFieldIDs        []string                `json:"droppedFieldIds,omitempty"`
	InheritedDroppedFields []InheritedDroppedField `json:"inheritedDroppedFields,omitempty"`
	RetainedDeclarations   []RetainedDeclaration   `json:"retainedDeclarations,omitempty"`
	Tags                   []string                `json:"tags,omitempty"`
	PanoramaLayer          string                  `json:"panoramaLayer,omitempty"`
	Mode                   string                  `json:"mode"`
	StorageLayout          string                  `json:"storageLayout"`
	StorageBinding         *StorageBinding         `json:"storageBinding,omitempty"`
	Properties             []Property              `json:"properties"`
	Indexes                []Index                 `json:"indexes,omitempty"`
	Lifecycle              *SchemaLifecycle        `json:"lifecycle,omitempty"`
	QualityRules           []DataQualityRule       `json:"qualityRules,omitempty"`
}

// StorageBinding identifies the primary table that determines entity identity.
// Additional property sources must join its IDColumn through a unique key.
type StorageBinding struct {
	DataSourceID string `json:"dataSourceId"`
	Namespace    string `json:"namespace,omitempty"`
	Table        string `json:"table"`
	IDColumn     string `json:"idColumn,omitempty"`
	TenantColumn string `json:"tenantColumn,omitempty"`
}

// PropertyMapping binds a field to one physical column. An omitted table uses
// the primary table; secondary tables require a unique KeyColumn. Credentials
// and arbitrary SQL are never part of a definition.
type PropertyMapping struct {
	DataSourceID string `json:"dataSourceId"`
	Namespace    string `json:"namespace,omitempty"`
	Table        string `json:"table,omitempty"`
	Column       string `json:"column"`
	KeyColumn    string `json:"keyColumn,omitempty"`
	TenantColumn string `json:"tenantColumn,omitempty"`
}

type Property struct {
	InheritedFrom string `json:"inheritedFrom,omitempty"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	// DataType supports string, text, longtext, uuid, int64, decimal, boolean,
	// and timestamp. Text byte budgets are defined in limits.go.
	DataType            string           `json:"dataType"`
	FileKind            FilePropertyKind `json:"fileKind,omitempty"`
	Required            bool             `json:"required,omitempty"`
	Nullable            bool             `json:"nullable,omitempty"`
	ReadOnly            bool             `json:"readOnly,omitempty"`
	Deprecated          bool             `json:"deprecated,omitempty"`
	BackfillFromFieldID string           `json:"backfillFromFieldId,omitempty"`
	Precision           int              `json:"precision,omitempty"`
	Scale               int              `json:"scale,omitempty"`
	EnumID              string           `json:"enumId,omitempty"`
	// EnumValues and EnumETag are derived read metadata. Definition writes may
	// provide only EnumID; services resolve these from the current tenant Enum.
	EnumValues  []EnumValue      `json:"enumValues,omitempty"`
	EnumETag    string           `json:"enumEtag,omitempty"`
	Default     json.RawMessage  `json:"default,omitempty"`
	Mapping     *PropertyMapping `json:"mapping,omitempty"`
	Calculation *Calculation     `json:"calculation,omitempty"`
}

type Index struct {
	InheritedFrom string   `json:"inheritedFrom,omitempty"`
	Type          string   `json:"type,omitempty"`
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Unique        bool     `json:"unique"`
	FieldIDs      []string `json:"fieldIds"`
}

type Enum struct {
	Values []EnumValue `json:"values"`
}
type EnumValue struct {
	Code       string `json:"code"`
	Label      string `json:"label"`
	Deprecated bool   `json:"deprecated,omitempty"`
}

type LinkProperty struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	DataType string `json:"dataType"`
}

type Link struct {
	Composition        bool           `json:"composition,omitempty"`
	RequiredOwner      bool           `json:"requiredOwner,omitempty"`
	CascadeDeleteParts bool           `json:"cascadeDeleteParts,omitempty"`
	Temporal           bool           `json:"temporal,omitempty"`
	Ordered            bool           `json:"ordered,omitempty"`
	Properties         []LinkProperty `json:"properties,omitempty"`
	ContextSchemaID    string         `json:"contextSchemaId,omitempty"`
	SourceSchemaID     string         `json:"sourceSchemaId"`
	TargetSchemaID     string         `json:"targetSchemaId"`
	ForwardName        string         `json:"forwardName"`
	ReverseName        string         `json:"reverseName"`
	Cardinality        string         `json:"cardinality"`
	OnDelete           string         `json:"onDelete"`
	Topology           string         `json:"topology,omitempty"`
	// An omitted binding preserves definition-only Links. Runtime traversal
	// requires an explicit binding and a successful Data publication.
	StorageBinding *LinkStorageBinding `json:"storageBinding,omitempty"`
}

// LinkStorageBinding selects platform-managed relation facts or a read-only
// relation in an external database. Junction and foreign_key bindings are
// limited to one data source; they do not imply cross-source SQL execution.
type LinkStorageBinding struct {
	Mode             string `json:"mode"`
	DataSourceID     string `json:"dataSourceId,omitempty"`
	Namespace        string `json:"namespace,omitempty"`
	Table            string `json:"table,omitempty"`
	SourceColumn     string `json:"sourceColumn,omitempty"`
	TargetColumn     string `json:"targetColumn,omitempty"`
	TenantColumn     string `json:"tenantColumn,omitempty"`
	ForeignKeySide   string `json:"foreignKeySide,omitempty"`
	ForeignKeyColumn string `json:"foreignKeyColumn,omitempty"`
}

type LinkWriteRequest struct {
	ValidFrom string                     `json:"validFrom,omitempty"`
	ValidTo   string                     `json:"validTo,omitempty"`
	Values    map[string]json.RawMessage `json:"values,omitempty"`
	ContextID string                     `json:"contextId,omitempty"`
	SourceID  string                     `json:"sourceId"`
	TargetID  string                     `json:"targetId"`
}

type LinkInstance struct {
	ValidFrom string                     `json:"validFrom,omitempty"`
	ValidTo   string                     `json:"validTo,omitempty"`
	Values    map[string]json.RawMessage `json:"values,omitempty"`
	ContextID string                     `json:"contextId,omitempty"`
	ID        string                     `json:"id"`
	LinkID    string                     `json:"linkId"`
	SourceID  string                     `json:"sourceId"`
	TargetID  string                     `json:"targetId"`
	ETag      string                     `json:"etag"`
}

// Callable definitions are discoverable metadata in the first increment;
// invocation is advertised separately in capabilities.
type Callable struct {
	Input  []Property `json:"input,omitempty"`
	Output []Property `json:"output,omitempty"`
	// TargetSchemaIDs associates Action metadata with existing schemas. It does
	// not grant invocation or instance access and is unsupported on Function.
	TargetSchemaIDs []string              `json:"targetSchemaIds,omitempty"`
	FunctionID      string                `json:"functionId,omitempty"`
	ArtifactRef     string                `json:"artifactRef,omitempty"`
	SideEffects     string                `json:"sideEffects"`
	DataWrite       []DataWriteCapability `json:"dataWrite,omitempty"`
	RecordRead      *ActionRecordRead     `json:"recordRead,omitempty"`
	Runtime         *ScriptRuntime        `json:"runtime,omitempty"`
	TestCases       []CallableTestCase    `json:"testCases,omitempty"`
}

type Organization struct {
	ID         string `json:"id"`
	TenantID   string `json:"tenantId"`
	CategoryID string `json:"categoryId,omitempty"`
	Name       string `json:"name"`
}

type CurrentDefinition struct {
	Definition Definition `json:"definition"`
	ETag       string     `json:"etag"`
	Status     string     `json:"status"`
}

type Publication struct {
	ID           string `json:"id"`
	TenantID     string `json:"tenantId"`
	DefinitionID string `json:"definitionId"`
	Status       string `json:"status"`
	Error        string `json:"error,omitempty"`
}

type PrepareRequest struct {
	OperationID    string     `json:"operationId"`
	Definition     Definition `json:"definition"`
	PreviousDigest string     `json:"previousDigest"`
	Digest         string     `json:"digest"`
}

type PrepareResult struct {
	OperationID     string                  `json:"operationId"`
	Status          string                  `json:"status"`
	Statements      []string                `json:"statements,omitempty"`
	FieldRetirement []FieldRetirementImpact `json:"fieldRetirement,omitempty"`
}

type FieldRetirementImpact struct {
	FieldID            string `json:"fieldId"`
	SavedQuery         bool   `json:"savedQuery"`
	Calculation        bool   `json:"calculation"`
	StageCalculation   bool   `json:"stageCalculation,omitempty"`
	StageRouting       bool   `json:"stageRouting,omitempty"`
	CSVImport          bool   `json:"csvImport,omitempty"`
	Index              bool   `json:"index,omitempty"`
	CallableWrite      bool   `json:"callableWrite,omitempty"`
	ActionRecordRead   bool   `json:"actionRecordRead,omitempty"`
	FunctionRecordRead bool   `json:"functionRecordRead,omitempty"`
	PermissionPolicy   bool   `json:"permissionPolicy,omitempty"`
	ScanIncomplete     bool   `json:"scanIncomplete"`
}

type ActivateRequest struct {
	OperationID  string `json:"operationId"`
	DefinitionID string `json:"definitionId"`
	Digest       string `json:"digest"`
}

type ManagedLinkLifecycle struct {
	Digest  string `json:"digest"`
	Restore bool   `json:"restore,omitempty"`
	Preview bool   `json:"preview,omitempty"`
}

type Instance struct {
	ID       string                     `json:"id"`
	SchemaID string                     `json:"schemaId"`
	Values   map[string]json.RawMessage `json:"values"`
	ETag     string                     `json:"etag"`
}

type WriteRequest struct {
	Values         map[string]json.RawMessage `json:"values"`
	IdempotencyKey string                     `json:"idempotencyKey,omitempty"`
}

type QuerySpec struct {
	IncludeSubtypes bool            `json:"includeSubtypes,omitempty"`
	AsOf            string          `json:"asOf,omitempty"`
	From            Source          `json:"from"`
	Via             *LinkTraversal  `json:"via,omitempty"`
	Relation        *RelationFilter `json:"relation,omitempty"`
	Rows            *RowQuery       `json:"rows,omitempty"`
	Aggregate       *AggregateQuery `json:"aggregate,omitempty"`
	Where           *Expression     `json:"where,omitempty"`
	Select          []string        `json:"select"`
	OrderBy         []Order         `json:"orderBy,omitempty"`
	Page            Page            `json:"page"`
}

// RelationFilter keeps root instances with or without a visible neighbor.
// Direction is relative to the root instance.
type RelationFilter struct {
	LinkID           string      `json:"linkId"`
	Direction        string      `json:"direction"`
	Operator         string      `json:"operator"`
	Where            *Expression `json:"where,omitempty"`
	NeighborSchemaID string      `json:"neighborSchemaId,omitempty"`
}

// LinkTraversal restricts the result Schema to one-hop neighbors of InstanceID.
// Direction is relative to the Link definition. From, projection, predicates,
// ordering and pagination describe the result endpoint, not the starting one.
type LinkTraversal struct {
	ContextID  string `json:"contextId,omitempty"`
	LinkID     string `json:"linkId"`
	Direction  string `json:"direction"`
	InstanceID string `json:"instanceId"`
}

type Source struct {
	SchemaID string `json:"schemaId,omitempty"`
	Category string `json:"category,omitempty"`
	Schema   string `json:"schema,omitempty"`
}

type Expression struct {
	Op    string          `json:"op"`
	Field string          `json:"field,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
	// Parameter is allowed only in a saved-query template. Ordinary queries
	// reject unbound placeholders; parameter values are supplied per execution.
	Parameter string              `json:"parameter,omitempty"`
	ValueRef  *PermissionValueRef `json:"valueRef,omitempty"`
	Args      []Expression        `json:"args,omitempty"`
}
type Order struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}
type Page struct {
	Limit  int    `json:"limit"`
	Cursor string `json:"cursor,omitempty"`
}
type QueryResult struct {
	AsOf          string         `json:"asOf,omitempty"`
	Data          []Instance     `json:"data"`
	Fields        []Property     `json:"fields"`
	RowMode       bool           `json:"rowMode,omitempty"`
	Rows          []QueryRow     `json:"rows,omitempty"`
	AggregateMode bool           `json:"aggregateMode,omitempty"`
	AggregateRows []AggregateRow `json:"aggregateRows,omitempty"`
	NextCursor    string         `json:"nextCursor,omitempty"`
	HasMore       bool           `json:"hasMore"`
}

type Principal struct {
	Subject   string `json:"subject"`
	TenantID  string `json:"tenantId"`
	ExpiresAt int64  `json:"expiresAt"`
}

type AuthorizationRequest struct {
	Operation  string `json:"operation"`
	ResourceID string `json:"resourceId,omitempty"`
	Kind       Kind   `json:"kind,omitempty"`
}

// Empty field lists grant no fields. Only an explicit "*" grants all fields.
type Decision struct {
	LinkPropertyScope bool        `json:"linkPropertyScope,omitempty"`
	Allow             bool        `json:"allow"`
	ReadFields        []string    `json:"readFields"`
	WriteFields       []string    `json:"writeFields"`
	RowFilter         *Expression `json:"rowFilter,omitempty"`
	NewRowFilter      *Expression `json:"newRowFilter,omitempty"`
	State             string      `json:"state"`
	ContextDigest     string      `json:"contextDigest,omitempty"`
	ContextSchemaIDs  []string    `json:"contextSchemaIds,omitempty"`
}

type Error struct {
	ClientKey string `json:"clientKey,omitempty"`
	FieldID   string `json:"fieldId,omitempty"`
	Code      string `json:"code"`
	Message   string `json:"message"`
}

func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("generate ID: %w", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	s := hex.EncodeToString(b[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}
