// The implemented HTTP contract mirrors contracts/model.go. Numeric int64 and
// decimal values travel as strings; JsonValue also supports other JSON values.
export type JsonValue = null | boolean | string | number | JsonValue[] | { [key: string]: JsonValue }
export type Values = Record<string, JsonValue>
export type WriteOperation = 'create' | 'update' | 'delete' | 'upsert' | 'bulk_create' | 'bulk_update' | 'bulk_delete' | 'bulk_upsert'
export type ConflictPolicy = 'check' | 'overwrite'
export interface WriteMatch { id?: string; indexId?: string; values?: Values }
export interface UpsertRequest { match: WriteMatch; values: Values; conflictPolicy?: ConflictPolicy; idempotencyKey: string }
export interface BulkWriteItem { clientKey: string; id?: string; ifMatch?: string; match?: WriteMatch; values?: Values }
export interface BulkWriteRequest { atomic: true; items: BulkWriteItem[]; conflictPolicy?: ConflictPolicy; idempotencyKey: string }
export interface WriteResult { schemaId: string; clientKey?: string; outcome: 'created' | 'updated' | 'deleted'; id: string; etag?: string; values?: Values }
export interface BulkWriteResult { schemaId: string; atomic: true; committed: true; replayed?: boolean; results: WriteResult[] }
export interface WriteOperationCapability { name: WriteOperation; allowed: boolean; reason?: string; writeFields: string[] }
export interface WriteCapabilities {
  schemaId: string; operations: WriteOperationCapability[]; fields: Property[]
  matchModes: string[]; uniqueKeys: { id: string; name: string; fieldIds: string[] }[]
  overwriteAllowed: boolean; overwriteWriteFields?: string[]; overwriteUniqueKeyIds?: string[]
  maxBulkItems: number; maxRequestBytes: number; maxResponseBytes: number
}
export type Kind = 'schema' | 'enum' | 'link' | 'action' | 'function'
export type DataType = 'string' | 'text' | 'longtext' | 'uuid' | 'int64' | 'decimal' | 'boolean' | 'timestamp'

export interface StorageBinding {
  dataSourceId: string
  namespace?: string
  table: string
  idColumn?: string
  tenantColumn?: string
}
export interface PropertyMapping {
  dataSourceId: string
  namespace?: string
  table?: string
  column: string
  keyColumn?: string
  tenantColumn?: string
}
export interface CalculationRelationStep {
  linkId: string
  direction: 'out' | 'in'
  neighborSchemaId: string
  where?: Expression
}
export interface CalculationRelation extends Partial<CalculationRelationStep> {
  fieldId?: string
  path?: CalculationRelationStep[]
}
export interface Property {
  inheritedFrom?: string
  fileKind?: 'attachment' | 'image' | 'attachment-list' | 'image-list'
  deprecated?: boolean
  backfillFromFieldId?: string
  id: string
  name: string
  dataType: DataType
  required?: boolean
  nullable?: boolean
  readOnly?: boolean
  precision?: number
  scale?: number
  enumId?: string
  enumValues?: EnumValue[]
  enumEtag?: string
  default?: JsonValue
  mapping?: PropertyMapping
  calculation?: { strategy: 'virtual' | 'stored_sync'; expression: { op: 'add' | 'subtract' | 'multiply' | 'count' | 'sum' | 'avg' | 'min' | 'max'; relation?: CalculationRelation; args: { fieldId: string }[] } }
}
export interface Index {
  inheritedFrom?: string
  type?: 'fulltext'
  id: string
  name: string
  unique: boolean
  fieldIds: string[]
}
export interface Schema {
  baseSchemaRef?: { id: string }
  abstract?: boolean
  ancestorIds?: string[]
  droppedFieldIds?: string[]
  inheritedDroppedFields?: { fieldId: string; inheritedFrom: string }[]
  retainedDeclarations?: { kind: 'field' | 'index' | 'droppedField'; id: string; declaredBy: string; retainedBy: string }[]
  tags?: string[]
  panoramaLayer?: 'L1' | 'L2' | 'L3'
  mode: string
  storageLayout: string
  properties: Property[]
  indexes?: Index[]
  storageBinding?: StorageBinding
  lifecycle?: SchemaLifecycle
  qualityRules?: DataQualityRule[]
}

export interface DataQualityRule {
  id: string
  name: string
  kind: 'assertion' | 'duplicate'
  condition?: Expression
  fieldIds?: string[]
  enforce?: boolean
}
export interface DataQualityCatalog { schemaId: string; rules: DataQualityRule[]; fields: Property[] }
export interface DataQualityCheckRequest { ruleIds?: string[]; limit?: number; cursor?: string }
export interface DataQualityIssue { instance: Instance; ruleIds: string[] }
export interface DataQualityCheckResult extends DataQualityCatalog { data: DataQualityIssue[]; checked: number; hasMore: boolean; nextCursor?: string }

export interface StageApproval {
	reminderAfterMinutes?: number
	reminderEveryMinutes?: number
	reminderLimit?: number
  assignee?: string
  assigneeRoleId?: string
  assigneeUserGroupId?: string
  mode?: 'any' | 'all'
  approveTransitionId: string
  returnTransitionId: string
}

export interface LifecycleRouting {
  branches: { when: Expression; transitionId: string }[]
  defaultTransitionId: string
}

export interface LifecycleStage {
  routing?: LifecycleRouting
  approval?: StageApproval
  computeOnCreate?: boolean
  computeOnUpdate?: boolean
  computeOnLinkCreate?: boolean
  computeOnLinkDelete?: boolean
  computeFunctionId?: string
  computeInputs?: Record<string, string>
  notifyAccountIds?: string[]
  id: string
  name: string
}

export interface CSVImportSummary {
  revision?: number
  id: string
  schemaId: string
  status: string
  completedChunks: number
  controlRevision?: number
  totalChunks: number
  skippedRows?: number
  error?: { code: string; message: string; clientKey?: string }
}

export interface CSVImportRepair { schemaId: string; schemaEtag: string; revision: number; clientKeys: string[]; canSkipRows?: boolean; links?: ImportLinkCreate[] }
export interface ImportLinkCreate { linkId: string; clientKey: string; source: { id?: string; clientKey?: string }; target: { id?: string; clientKey?: string }; validFrom?: string; validTo?: string }
export interface ImportPreviewRow { rowNumber: number; cells: string[] }
export interface ImportPreviewIssue { rowNumber: number; column: number; code: string; message: string }
export interface ImportPreview { schemaId: string; schemaEtag: string; sheetNames: string[]; sheetName: string; headers: string[]; rows: ImportPreviewRow[]; fields: Property[]; issues: ImportPreviewIssue[] }
export interface ImportMatches { schemaId: string; fieldId: string; matches: { index: number; status: 'matched' | 'not_found' | 'ambiguous'; id?: string }[] }
export interface CSVImportSkippedRow { chunk: number; clientKey: string }
export interface CSVImportRow { schemaId: string; schemaEtag: string; operation: 'create'; clientKey: string; values: Values }

export interface RecordLifecycle {
  approvals?: { id: string; canDecide: boolean; canTransfer?: boolean; etag?: string; mode?: 'any' | 'all'; pending?: number; approved?: number; delegateId?: string; delegateUntil?: string; canDelegate?: boolean; canRevokeDelegation?: boolean; requiresDecisionETag?: boolean }[]
  stageId: string
  stageUnknown?: boolean
  stages: LifecycleStage[]
  transitions?: LifecycleTransition[]
  available?: string[]
  truncated?: boolean
  history: {
    automatic?: boolean
    eventType?: 'record.lifecycle.created' | 'record.lifecycle.updated' | 'record.lifecycle.link_created' | 'record.lifecycle.link_deleted'
    id: string
    name?: string
    from: string
    to: string
    at: string
    note?: string
    notificationFailed?: boolean
    notificationFailureCode?: string
    notificationRetryAllowed?: boolean
    compute?: { status: string; invocationId?: string; failureCode?: string; retryAllowed?: boolean }
  }[]
}

export interface RecordHistoryEntry {
  id: string
  operation: 'create' | 'update' | 'delete' | 'restore'
  actorId: string
  createdAt: string
  changedFieldIds: string[]
  restoredFrom?: string
}
export interface RecordHistoryPage {
  data: RecordHistoryEntry[]
  hasMore: boolean
  nextCursor?: string
  currentEtag?: string
  deleted: boolean
}
export interface RecordHistoryFieldChange {
  fieldId: string
  before?: JsonValue
  after?: JsonValue
  restorable?: boolean
}
export interface RecordHistoryDetail {
  entry: RecordHistoryEntry
  fields: Property[]
  changes: RecordHistoryFieldChange[]
  restoreChanges: RecordHistoryFieldChange[]
  currentEtag?: string
  deleted: boolean
}
export interface RecordHistoryRestoreRequest { fieldIds: string[]; idempotencyKey: string }
export interface RecordHistoryRestoreResult { instance: Instance; restoredRevisionId: string; recreated: boolean; replayed?: boolean }

export interface LifecycleTransition {
  id: string
  name: string
  from: string
  to: string
}

export interface SchemaLifecycle {
  initialStageId: string
  stages: LifecycleStage[]
  transitions?: LifecycleTransition[]
}

export type DataSourceDriver = 'mysql' | 'postgresql'
export type SourceTLSMode = 'disable' | 'require' | 'verify-full'
export type SourceVersionPolicy = 'auto' | 'pinned'
export interface SourceVersionOption {
  driver: DataSourceDriver
  versionLine: string
  label: string
  status: 'supported' | 'pending'
}
export interface SourceCompatibility {
  connected: boolean
  compatibilityStatus: 'supported' | 'unsupported' | 'mismatch' | 'failed' | 'pending'
  detectedProduct?: string
  serverVersion?: string
  versionLine?: string
  capabilityProfile?: string
  capabilities: string[]
  checkedAt: string
  code?: string
  message?: string
}
export interface DataSource {
  id: string
  tenantId: string
  name: string
  driver: DataSourceDriver
  database: string
  enabled: boolean
  tenantIsolation: 'column' | 'dedicated'
  etag: string
  host?: string
  port?: number
  username?: string
  tlsMode?: SourceTLSMode
  channelBinding?: 'require' | 'prefer'
  passwordSet?: boolean
  versionPolicy?: SourceVersionPolicy
  expectedVersionLine?: string
  compatibility?: SourceCompatibility
}
// SQLite is provisioned by the operator, never editable as a network connection.
export type MappingSource = Omit<DataSource, 'driver'> & { driver: DataSourceDriver | 'sqlite'; sqliteWritable?: boolean; sqliteLinkWrites?: boolean }
export interface DataSourceInput {
  name: string
  driver: DataSourceDriver
  host: string
  port: number
  database: string
  username: string
  password?: string
  tlsMode: SourceTLSMode
  channelBinding?: 'require' | 'prefer'
  enabled: boolean
  tenantIsolation: 'column' | 'dedicated'
  versionPolicy?: SourceVersionPolicy
  expectedVersionLine?: string
}
export interface SourceDatabaseMetric {
  available: boolean
  value?: string
  unit: 'connections' | 'bytes' | 'queries/s'
  scope: 'instance' | 'database'
  basis: string
  sampleWindowMs?: number
  reason?: string
}
export interface SourceOverview {
  sourceId: string
  etag: string
  checkedAt: string
  serverVersion: string
  database: string
  charset?: string
  metrics: { connections: SourceDatabaseMetric; storageBytes: SourceDatabaseMetric; qps: SourceDatabaseMetric }
}
export interface SourceTableInfo { namespace: string; name: string; type: string; columnCount?: number; primaryKeyCount?: number }
export interface SourceColumn {
  name: string
  databaseType: string
  dataType: DataType | string
  nullable: boolean
  primaryKey: boolean
  generated: boolean
  precision?: number
  scale?: number
  maxLength?: number
  position: number
  defaultValue?: string | null
  comment?: string
}
export interface SourceIndex { name: string; type?: 'fulltext'; unique: boolean; primary: boolean; columns: string[]; predicate?: string; lookupDisabled?: boolean }
export interface SourceTable { namespace: string; name: string; columns: SourceColumn[]; indexes: SourceIndex[]; signature: string }
export interface SourceTestResult {
  success: boolean
  serverVersion: string
  compatibility: SourceCompatibility
  grants?: Record<'create' | 'select' | 'insert' | 'update' | 'delete', boolean>
  grantsUnavailable?: boolean
}
export interface SourceQueryResult { columns: string[]; rows: (string | null)[][]; hasMore: boolean; limit: number; elapsedMs: number }
export interface SourceSQLToolResult { sql: string; valid: boolean; dialect: string; message: string }
export interface StorageMappingTable {
  dataSourceId?: string
  dataSourceName: string
  driver: string
  namespace: string
  table: string
  keyColumn: string
  tenantColumn?: string
}
export interface StoragePropertyMapping extends StorageMappingTable {
  propertyId: string
  propertyName: string
  column: string
  databaseType: string
  exists: boolean
}
export interface SchemaStorageMapping {
  schemaId: string
  definitionETag: string
  managed: boolean
  mode: string
  primary: StorageMappingTable
  properties: StoragePropertyMapping[]
}
export interface EnumValue { code: string; label: string; deprecated?: boolean }
export interface Enum { values: EnumValue[] }
export interface LinkProperty { id: string; name: string; dataType: 'string' | 'int64' | 'decimal' | 'boolean' }
export type LinkValues = Record<string, string | boolean>
export interface Link {
  composition?: boolean
  requiredOwner?: boolean
  cascadeDeleteParts?: boolean
  temporal?: boolean
  ordered?: boolean
  properties?: LinkProperty[]
  contextSchemaId?: string
  topology?: 'tree' | 'dag'
  sourceSchemaId: string
  targetSchemaId: string
  forwardName: string
  reverseName: string
  cardinality: '1:1' | '1:N' | 'N:1' | 'N:M'
  onDelete: string
  storageBinding?: LinkStorageBinding
}
export interface LinkStorageBinding {
  mode: 'managed' | 'junction' | 'foreign_key'
  dataSourceId?: string
  namespace?: string
  table?: string
  sourceColumn?: string
  targetColumn?: string
  tenantColumn?: string
  foreignKeySide?: 'source' | 'target'
  foreignKeyColumn?: string
}
// sourceSchemaId is the navigation start and targetSchemaId its result,
// including for the reverse direction returned by Metadata.
export interface SchemaLink {
  composition?: boolean
  requiredOwner?: boolean
  cascadeDeleteParts?: boolean
  temporal?: boolean
  ordered?: boolean
  contextSchemaId?: string
  topology?: Link['topology'] | ''
  storageMode?: LinkStorageBinding['mode']
  hasStorageBinding?: boolean
  hasProperties?: boolean
  linkRef: { id: string }
  direction: 'out' | 'in'
  name: string
  sourceSchemaId: string
  targetSchemaId: string
  cardinality: Link['cardinality']
}
export interface LinkOrderItem extends LinkInstance { previousEdgeId?: string; nextEdgeId?: string }
export interface LinkOrderPage extends LinkInstancePage { data: LinkOrderItem[]; etag: string; complete: boolean }
export interface LinkOrderChange { sourceId: string; edgeId?: string; targetId?: string; beforeId?: string; afterId?: string; values?: LinkValues }
export interface LinkOrderResult { etag: string; instance: LinkInstance }
export interface LinkInstancePage extends Page<LinkInstance> { readableFields?: string[]; asOf?: string }
export interface LinkWriteCapabilities {
  temporal?: boolean
  ordered?: boolean
  linkId: string; canQuery: boolean; canCreate: boolean; canDelete: boolean
  readableFields: string[]; writableFields: string[]; editableFields: string[]
}
export interface LinkValidity { validFrom: string; validTo?: string }
export interface LinkInstance { validFrom?: string; validTo?: string; values?: LinkValues; contextId?: string; id: string; linkId: string; sourceId: string; targetId: string; etag: string }
export interface LinkNeighborhood {
  pathStatus?: 'found' | 'unreachable' | 'depth_limit'
  nodes: { id: string; depth: number }[]
  edges: { sourceId: string; targetId: string; linkId?: string }[]
  truncated: boolean
}
export interface InstancePath {
  pathStatus: 'found' | 'unreachable' | 'depth_limit'
  nodes: { schemaId: string; id: string; depth: number }[]
  edges: { sourceId: string; targetId: string; linkId: string }[]
  truncated: boolean
}
export interface LinkTraversal { contextId?: string; linkId: string; direction: 'out' | 'in'; instanceId: string }
export interface Callable {
  input?: Property[]
  output?: Property[]
  targetSchemaIds?: string[]
  functionId?: string
  artifactRef?: string
  sideEffects: 'none' | 'dataWrite' | 'externalWrite'
  dataWrite?: DataWriteCapability[]
  recordRead?: { schemaId: string; instanceInputId: string; fieldIds: string[] }
  runtime?: ScriptRuntime
  testCases?: CallableTestCase[]
}
export interface DataWriteCapability { fieldBindings?: Record<string, string>; schemaId?: string; linkId?: string; operations: ('create' | 'update' | 'delete' | 'upsert')[] }
export interface CallableTestCase { id: string; name: string; input: Values }
export interface SourceDiagnostic { code: string; message: string; line: number; column?: number; endLine?: number; endColumn?: number }
export type ScriptLanguage = 'python' | 'javascript' | 'go'
export interface ScriptRuntime { language: ScriptLanguage; source: string; entrypoint: string; timeoutSeconds: number }
export interface SourceToolResult { source: string; diagnostics: SourceDiagnostic[] }
export interface ExecutionCapabilities { scheduleModes?: ScheduleMode[]; maxScheduleDelegationDays?: number; scheduleBacklogPolicies?: ScheduleBacklogPolicy[]; invocation: boolean; runtimes: string[]; synchronous: boolean; async?: boolean; asyncActionRecordRead?: boolean; boundActionRecordRead?: boolean; asyncActionRecordWrite?: boolean; asyncWriteActions?: boolean; asyncLinkWriteActions?: boolean; actionInlineSource?: boolean; draftInvocation?: boolean; dataWriteTransactions?: boolean; dataWriteDraftInvocation?: boolean; maxTransactionItems?: number; sideEffects?: string[]; reason?: string }
export interface Invocation {
  id: string
  definitionId: string
  definitionName: string
  kind: Kind
  status: 'queued' | 'running' | 'committing' | 'succeeded' | 'failed' | 'timed_out' | 'canceled' | 'interrupted'
  attempt?: number
  transaction?: { status: string; committed: boolean; operationCount: number }
  output?: Values
  error?: { code: string; message: string }
  createdAt: string
  firstClaimedAt?: string
  finishedAt?: string
  codeDigest: string
  mode?: 'current' | 'draft'
  draftEtag?: string
  diagnostics?: SourceDiagnostic[]
}
export type InvocationSummary = Pick<Invocation, 'id' | 'definitionName' | 'kind' | 'status' | 'createdAt' | 'finishedAt'> & { attempt: number }
export interface InvocationPage { data: InvocationSummary[]; nextCursor?: string }
export type ScheduleMode = 'interval' | 'daily' | 'weekly' | 'cron'
export type ScheduleBacklogPolicy = 'coalesce' | 'skip_missed' | 'catch_up'
export type ScheduleTiming =
  | { everySeconds: number; calendar?: never; cron?: never }
  | { calendar: { at: string; timeZone: string; weekday?: number }; everySeconds?: never; cron?: never }
  | { cron: { expression: string; timeZone: string }; everySeconds?: never; calendar?: never }
export type ScheduleRequest = ScheduleTiming & { definitionId: string; input: Values; delegationDays?: number; backlogPolicy?: ScheduleBacklogPolicy }
export type ScheduleTrigger =
  | { outcome: 'queued'; dueAt: number; jobId: string }
  | { outcome: 'retrying' | 'waiting_overlap' | 'waiting_queue'; dueAt: number; retryAt: number }
  | { outcome: 'overlap' | 'queue_full' | 'rejected' | 'missed'; dueAt: number }
export type ScheduleSummary = { id: string; nextAt: number; expiresAt: number; lastTrigger?: ScheduleTrigger } & (
  (ScheduleTiming & { definitionId: string; invalid?: false; delegationDays?: number; backlogPolicy?: ScheduleBacklogPolicy }) |
  { invalid: true; definitionId?: never; everySeconds?: never; calendar?: never; cron?: never }
)
export interface Definition {
  id: string
  tenantId: string
  categoryId: string
  groupId: string
  kind: Kind
  name: string
  description?: string
  schema?: Schema
  enum?: Enum
  link?: Link
  action?: Callable
  function?: Callable
}
export type PropertyInput = Omit<Property, 'id'> & { id?: string }
export type IndexInput = Omit<Index, 'id'> & { id?: string }
export type SchemaInput = Omit<Schema, 'properties' | 'indexes'> & { properties: PropertyInput[]; indexes?: IndexInput[] }
export type CallableInput = Omit<Callable, 'input' | 'output'> & { input?: PropertyInput[]; output?: PropertyInput[] }
export type DefinitionInput = Omit<Definition, 'id' | 'tenantId' | 'schema' | 'action' | 'function'> & {
  id?: string
  tenantId?: string
  schema?: SchemaInput
  action?: CallableInput
  function?: CallableInput
}
export interface DefinitionRecord {
  definition: Definition
  etag: string
  status: string
  // Composed by the UI from independently authorized current and draft views.
  hasCurrent?: boolean
}
export interface Organization { id: string; tenantId: string; categoryId?: string; name: string }
export interface DefinitionDependencySummary {
  id: string; kind: Kind; name: string; categoryId: string; groupId: string
  view: 'current' | 'draft'; status?: DefinitionRecord['status']; etag: string
}
export interface DefinitionDependency { definition: DefinitionDependencySummary; reasons: string[] }
export interface DefinitionDependencyImpact {
  scope: 'direct-definition-references'
  definition: DefinitionDependencySummary
  dependencies: DefinitionDependency[]
  dependents: DefinitionDependency[]
}
export interface Page<T> { data: T[]; hasMore: boolean; nextCursor?: string }
export interface Publication { id: string; tenantId: string; definitionId: string; status: string; error?: string }
export interface SchemaFamilyMemberResult { definitionId: string; name: string; previousETag: string; etag: string; status?: string; statements?: string[] }
export interface SchemaFamilyAncestor { definitionId: string; name: string; etag: string; role: 'old-ancestor' | 'new-ancestor' | 'shared-ancestor' }
export interface SchemaFamilyPreview { rootId: string; etag: string; members: SchemaFamilyMemberResult[]; changeKind?: string; ancestors?: SchemaFamilyAncestor[] }
export interface SchemaFamilyPublication { id: string; tenantId: string; rootId: string; status: string; error?: string; members: SchemaFamilyMemberResult[]; planETag: string; changeKind?: string; ancestors?: SchemaFamilyAncestor[] }
export interface Preview {
  operationId: string
  status: string
  statements?: string[]
  fieldRetirement?: { fieldId: string; savedQuery: boolean; calculation: boolean; stageCalculation?: boolean; stageRouting?: boolean; csvImport?: boolean; index?: boolean; callableWrite?: boolean; actionRecordRead?: boolean; functionRecordRead?: boolean; permissionPolicy?: boolean; scanIncomplete: boolean }[]
}
export interface PermissionValueRef {
  source: 'user' | 'object'
  attribute?: 'id' | 'tenantId' | 'username' | 'displayName' | 'roleIds' | 'userGroupIds'
  schemaId?: string
  fieldId?: string
  instanceId?: string
  matchFieldId?: string
  matchUserAttribute?: 'id' | 'username'
  mode?: 'scalar' | 'set'
}
export interface Expression { op: string; field?: string; value?: JsonValue; parameter?: string; valueRef?: PermissionValueRef; args?: Expression[] }
export interface Source { schemaId?: string; category?: string; schema?: string }
export interface Order { field: string; direction: 'asc' | 'desc' }
export type AggregateOperation = 'count' | 'countDistinct' | 'sum' | 'avg' | 'min' | 'max'
export interface AggregateMeasure { id: string; op: AggregateOperation; field?: string; name?: string }
export interface QueryAggregate { groupBy?: string[]; measures: AggregateMeasure[] }
export interface QuerySpec {
  includeSubtypes?: boolean
  asOf?: string
  from: Source
  via?: LinkTraversal
  relation?: { linkId: string; direction: 'out' | 'in'; operator: 'exists' | 'not_exists'; where?: Expression; neighborSchemaId?: string }
  rows?: RowQuery
  aggregate?: QueryAggregate
  where?: Expression
  select: string[]
  orderBy?: Order[]
  page: { limit: number; cursor?: string }
}
export interface Instance { id: string; schemaId: string; values: Values; etag: string }
export interface CascadeDeleteNode {
  schemaId: string; id: string; depth: number
  parentId?: string; parentSchemaId?: string; linkId?: string; edgeId?: string
}
export interface CascadeDeletePreview {
  objectCount: number; linkCount: number; maxDepth: number; objects: CascadeDeleteNode[]
  batchObjectCount?: number; batchLinkCount?: number
  confirmation: string; expiresAt: string
}
export interface CascadeDeleteRequest { idempotencyKey: string; confirmation: string }
export interface CascadeDeleteResult {
  status: 'committed' | 'failed' | 'not_found'; committed: boolean; replayed: boolean
  objectCount?: number; linkCount?: number; remainingObjectCount?: number; error?: { code: string; message: string }
}
export interface RowQueryNode { id: string; schemaId: string; alias: string }
export interface RowQueryJoin { type?: 'left'; from: string; to: string; linkId: string; direction: 'out' | 'in' }
export interface RowQuery { nodes: RowQueryNode[]; joins: RowQueryJoin[] }
export interface QueryRowEntity { nodeId: string; schemaId: string; instanceId: string }
export interface QueryRow { id: string; values: Values; entities: QueryRowEntity[] }
export interface QueryResult { asOf?: string; data: Instance[]; fields: Property[]; rowMode?: boolean; rows?: QueryRow[]; aggregateMode?: boolean; aggregateRows?: { values: Values }[]; nextCursor?: string; hasMore: boolean }
export interface SavedQueryParameter { name: string; dataType: DataType; nullable: boolean; precision?: number; scale?: number; array?: boolean; enumId?: string }
export interface SavedQueryTemplate { query: QuerySpec; parameters: SavedQueryParameter[] }
export interface SavedQueryInput extends SavedQueryTemplate { name: string; source: { kind: 'visual' | 'ontology-sql'; text?: string; defaultCategoryId?: string } }
export interface SavedQuerySummary { groupId?: string; shared?: boolean; id: string; name: string; etag: string; createdAt: string; updatedAt: string }
export interface SavedQuery extends SavedQueryInput, SavedQuerySummary {}
export interface SQLRange { from: number; to: number; line: number; column: number }
export interface SQLDiagnostic { code: string; message: string; severity: 'error' | 'warning'; range: SQLRange }
export interface SQLParameter {
  name: string; dataType: DataType; nullable: boolean; precision?: number; scale?: number; ranges: SQLRange[]; provided: boolean
}
export interface OntologySQLRequest {
  text: string; parameters?: Record<string, JsonValue>; defaultCategoryId?: string; requestId?: string; cursorOffset?: number
}
export interface OntologySQLAnalysis {
  requestId: string; textHash: string; diagnostics: SQLDiagnostic[]; parameters: SQLParameter[]; fields: Property[]; query?: QuerySpec; scope?: RowQuery; ready: boolean
}
export interface SQLCompletion { label: string; insertText: string; detail: string; kind: string; range: SQLRange }
export interface OntologySQLCompletions { requestId: string; textHash: string; items: SQLCompletion[] }
export interface OntologySQLFormat { requestId: string; textHash: string; text: string; diagnostics: SQLDiagnostic[] }
export interface OntologySQLResult extends QueryResult { query: QuerySpec; requestId: string; textHash: string }
export interface QueryContextField extends Property {
  searchable?: boolean
  semanticSearchable?: boolean
  calculated?: boolean
  filterable: boolean
  sortable: boolean
}
export interface QueryContextModel { schemaId: string; categoryId: string; category: string; name: string; fields: QueryContextField[] }
export interface QueryContext { models: QueryContextModel[]; nextCursor?: string }
export interface QueryPathsRequest extends OntologySQLRequest { targetSchemaId: string }
export interface QueryPathStep { linkId: string; name: string; category: string; direction: 'out' | 'in'; fromAlias: string; toAlias: string; target: QueryContextModel }
export interface QueryPathCandidate { id: string; fromAlias: string; steps: QueryPathStep[]; text: string }
export interface QueryPathsResult { requestId: string; textHash: string; candidates: QueryPathCandidate[]; diagnostics: SQLDiagnostic[]; truncated: boolean }
export interface QueryFieldInsertionRequest extends OntologySQLRequest { schemaId: string; fieldId: string; alias?: string; selectionFrom: number; selectionTo: number }
export interface QueryFieldInsertionResult { requestId: string; textHash: string; text: string; from: number; to: number; diagnostics: SQLDiagnostic[] }
export interface SchemaSuggestion {
  name: string
  properties: { name: string; dataType: 'string' | 'text' | 'int64' | 'decimal' | 'boolean' | 'timestamp'; required: boolean }[]
}
export interface SchemaBundleSuggestion {
  schemas: { name: string; properties: (SchemaSuggestion['properties'][number] & { enumName?: string })[] }[]
  enums: { name: string; items: { code: string; label: string }[] }[]
  links: { name: string; sourceName: string; targetName: string; cardinality: Link['cardinality'] }[]
}
export interface MetadataCapabilities {
  schemaBundleSuggestions?: boolean
  schemaSuggestions?: boolean
  dataQuality?: boolean
  callableLifecycle?: 'pure-only'
  writeCallableLifecycle?: boolean
  externalDeclarationLifecycle?: boolean
  legacyWriteDeclarationLifecycle?: boolean
  disabledWriteCallableDelete?: boolean
  unpublishedDraftDelete?: boolean
  discardPublishedDraft?: boolean
  disabledEnumDelete?: boolean
  disabledCallableDelete?: boolean
  disabledManagedStorageDelete?: boolean
  callableLifecyclePreview?: boolean
  enumLifecycle?: boolean
  definitionOnlyLinkLifecycle?: boolean
  disabledDefinitionOnlyLinkDelete?: boolean
  managedLinkLifecycle?: boolean
  mappedLinkLifecycle?: boolean
  disabledMappedLinkDelete?: boolean
  managedSchemaLifecycle?: boolean
  mappedSchemaLifecycle?: boolean
  storageRecovery?: boolean
  disabledMappedSchemaDelete?: boolean
  actionRecordRead?: boolean
  boundActionRecordRead?: boolean
  dependencyImpact?: 'direct-definitions'
  definitions: Kind[]
  lifecycle: string[]
  definitionUpdates: string
  schemaModes: string[]
  storageLayouts: string[]
  invocation: boolean
  delete: boolean
  disable: boolean
  schemaInheritance: boolean
  schemaFamilyMigrations?: boolean
  schemaFamilyChanges?: string[]
  dbToSchema: boolean
  schemaMigrations?: { addFields: boolean; addIndexes: boolean; copyBackfill?: boolean; fieldDeprecation?: boolean; virtualOperandSwitch?: boolean; storedCalculation?: boolean; relationCalculation?: boolean; relationCalculationPath?: boolean; fieldAlteration?: boolean; destructive: boolean }
  enumReferences?: boolean
}
export interface SavedQuerySnapshot {
  id: string
  intervalMinutes: number
  resultRevision: number
  checkedAt: string
  expiresAt: string
  failed: boolean
}

export interface DataCapabilities {
  semanticSearch?: boolean
  knowledgeAnswers?: boolean
  schemaInheritance?: boolean
  schemaFamilyMigrations?: boolean
  schemaFamilyChanges?: string[]
  subtypeQueries?: boolean
  temporalLinks?: boolean
  importPreview?: ('csv' | 'xlsx')[]
  importMatches?: boolean
  csvImportLinks?: boolean
  csvImportTemporalLinks?: boolean
  dataQuality?: boolean
  recordHistory?: boolean
  recordHistoryRestore?: boolean
  approvalTransfers?: boolean
  approvalReminders?: boolean
  approvalAutoReminders?: boolean
  lifecycleConditionalRouting?: boolean
  maxLifecycleRoutingHops?: number
  approvalDelegations?: boolean
  maxApprovalDelegationDays?: number
  approvalReminderIntervalSeconds?: number
  stageApprovalSelectors?: ('account' | 'role' | 'userGroup')[]
  stageApprovalModes?: ('any' | 'all')[]
  maxStageApprovalCandidates?: number
  mappedCSVImports?: boolean
  multiSourceCSVImports?: boolean
  leftRowQueries?: boolean
  relationFilter?: 'managed-one-hop'
  mappedRelationFilter?: boolean
  backend: string
  schemaModes: string[]
  layouts: string[]
  operations: string[]
  dataTypes?: DataType[]
  maxTextBytes?: number
  maxLongTextBytes?: number
  maxRequestBytes?: number
  maxPageSize: number
  maxSortFields: number
  links: boolean
  ontologySQL: boolean
  rowQueries?: boolean
  rowAggregates?: boolean
  maxRowJoins?: number
  queryPathPlanning?: boolean
  batch: boolean
  calculatedProperties: boolean
  aggregates?: boolean
  aggregateOperations?: AggregateOperation[]
  maxAggregateGroups?: number
  maxAggregateGroupFields?: number
  maxAggregateMeasures?: number
  savedQueries?: boolean
  savedQuerySharing?: boolean
  savedQuerySnapshots?: boolean
  savedQueryFieldReplacement?: boolean
  savedQueryBatchReplacement?: boolean
  savedQueryFieldFilter?: boolean
  savedQueryScope?: 'user'
  maxSavedQueries?: number
  maxSavedQueryBytes?: number
  maxSavedQueryParameters?: number
  aggregateMapped?: boolean
  aggregateMappedDrivers?: string[]
}

export interface User {
  sessionGroups?: { id: string; name: string }[]
  id: string
  tenantId: string
  username: string
  displayName: string
  enabled: boolean
  administrator: boolean
  roleIds: string[]
  etag: string
}
export interface Role { id: string; name: string; description: string; etag: string }
export interface Session { user: User; expiresAt: number; csrfToken: string }
export interface LoginRequest { tenant: string; username: string; password: string }
export interface UserInput {
  username: string
  displayName: string
  password?: string
  enabled: boolean
  administrator: boolean
  roleIds: string[]
}
export interface RoleInput { name: string; description: string }
// Identity groups are independent of the groups used to organize definitions.
export interface UserGroupInput {
  name: string
  description: string
  enabled: boolean
  roleIds: string[]
  userIds: string[]
}
export interface UserGroup extends UserGroupInput { id: string; etag: string }
export interface PermissionRule {
  linkPropertyScope?: boolean
  id: string
  roleId: string
  effect: 'allow' | 'deny'
  operation: string
  resourceId: string
  readFields: string[]
  writeFields: string[]
  rowFilter?: Expression | null
  newRowFilter?: Expression | null
}
export interface PermissionPolicy { rules: PermissionRule[] }
export interface PolicyRecord { current: PermissionPolicy; draft?: PermissionPolicy | null; etag: string; state: string; canDiscardDraft?: boolean }
export interface AuditRecord { id: string; actorId: string; operation: string; targetId: string; createdAt: string }
export interface Decision {
  linkPropertyScope?: boolean
  allow: boolean
  readFields: string[]
  writeFields: string[]
  rowFilter?: Expression | null
  newRowFilter?: Expression | null
  state: string
}
export interface SimulationRequest { userId: string; request: { operation: string; resourceId: string }; draft: boolean }
export interface SimulationResult { decision: Decision; reason: string; contextProtected?: boolean }

export interface FulltextSearchRequest { text: string; schemaIds: string[]; categoryId?: string; limit: number; cursor?: string }
export interface FulltextSearchResult { data: { schemaId: string; schemaName: string; id: string; fields: { fieldId: string; name: string; fragments: { text: string; match: boolean }[] }[] }[]; hasMore: boolean; nextCursor?: string }
