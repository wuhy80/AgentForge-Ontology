import type {
  SchemaSuggestion, SchemaBundleSuggestion,
  FulltextSearchRequest, FulltextSearchResult, DataCapabilities, DefinitionInput, DefinitionRecord, PropertyInput, Instance, Kind, MetadataCapabilities, ExecutionCapabilities, ScheduleRequest, ScheduleSummary, Invocation, InvocationPage, ScriptRuntime, SourceToolResult,
  WriteCapabilities, UpsertRequest, WriteResult, BulkWriteRequest, BulkWriteResult, WriteOperation,
  Organization, Page, Preview, Publication, SchemaFamilyPreview, SchemaFamilyPublication, QueryResult, QuerySpec, Values,
  AuditRecord, LoginRequest, PermissionPolicy, PolicyRecord, Role, RoleInput, Session, SimulationRequest, SimulationResult, User, UserInput, UserGroup, UserGroupInput,
  DataSource, MappingSource, DataSourceInput, SourceTableInfo, SourceTable, SourceTestResult, SourceQueryResult, SourceSQLToolResult, SchemaStorageMapping, SourceVersionOption, SourceOverview,
  SchemaLink, LinkOrderPage, LinkOrderChange, LinkOrderResult, LinkValues, LinkValidity, LinkWriteCapabilities, LinkInstance, LinkInstancePage, LinkNeighborhood, InstancePath,
  QueryContext, OntologySQLRequest, OntologySQLAnalysis, OntologySQLCompletions, OntologySQLFormat, OntologySQLResult,
  QueryPathsRequest, QueryPathsResult, QueryFieldInsertionRequest, QueryFieldInsertionResult,
  SavedQuery, SavedQueryInput, SavedQuerySummary, SavedQueryTemplate, SavedQuerySnapshot, DefinitionDependencyImpact, RecordLifecycle, CSVImportSummary, CSVImportRepair, CSVImportRow, CSVImportSkippedRow,
  RecordHistoryPage, RecordHistoryDetail, RecordHistoryRestoreRequest, RecordHistoryRestoreResult,
  CascadeDeletePreview, CascadeDeleteRequest, CascadeDeleteResult,
  DataQualityCatalog, DataQualityCheckRequest, DataQualityCheckResult,
  ImportPreview, ImportMatches, ImportLinkCreate, JsonValue,
} from './types'
import type { ConnectionDirectory, CreateConnection, CreatedConnection, OAuthAuthorization, OAuthPreview } from './external-auth'
import type { HelpStatus, HelpAnswer } from './help'
import type { SemanticRequest, SemanticResult, KnowledgeAnswer } from './semantic'

export class ApiError extends Error {
  readonly status: number
  readonly code: string
  readonly publication?: Publication

  constructor(status: number, code: string, message: string, publication?: Publication) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.publication = publication
  }
}

export class SchemaFamilyApiError extends ApiError {
  constructor(status: number, code: string, message: string, readonly familyPublication?: SchemaFamilyPublication) {
    super(status, code, message)
    this.name = 'SchemaFamilyApiError'
  }
}

export interface DefinitionFilters { categoryId?: string; kind?: Kind; view?: 'current' | 'draft' }
type RequestOptions = { method?: string; body?: unknown; rawBody?: Blob; contentType?: string; etag?: string; ifNoneMatch?: boolean; idempotencyKey?: string; signal?: AbortSignal; expectedStatus?: number; schemaFamily?: boolean }
const isObject = (value: unknown): value is Record<string, unknown> => value !== null && typeof value === 'object' && !Array.isArray(value)

function strongETag(value: string): string {
  let tag = value.trim()
  if (tag.startsWith('"') && tag.endsWith('"')) tag = tag.slice(1, -1)
  if (!tag || /["\s\x00-\x1f\x7f]/.test(tag) || tag.startsWith('W/')) {
    throw new ApiError(0, 'invalid_etag', '缺少有效的并发凭证，请重新读取后再提交')
  }
  return `"${tag}"`
}

function definitionRequest(definition: DefinitionInput): DefinitionInput {
  const property = ({ enumValues: _values, enumEtag: _etag, ...input }: PropertyInput): PropertyInput => input
  return {
    ...definition,
    ...(definition.schema ? { schema: { ...definition.schema, ancestorIds: undefined, inheritedDroppedFields: undefined, retainedDeclarations: undefined, properties: definition.schema.properties.filter(field => !field.inheritedFrom).map(property), indexes: definition.schema.indexes?.filter(index => !index.inheritedFrom) } } : {}),
    ...(definition.action ? { action: { ...definition.action, input: definition.action.input?.map(property), output: definition.action.output?.map(property) } } : {}),
    ...(definition.function ? { function: { ...definition.function, input: definition.function.input?.map(property), output: definition.function.output?.map(property) } } : {}),
  }
}

// Credentials live only in this instance. All calls stay under the same-origin
// development proxy and never follow redirects carrying session credentials.
export class ApiClient {
  private readonly token?: string
  private csrfToken = ''
  private readonly onUnauthorized?: () => void
  private invalidated = false

  constructor(token?: string, onUnauthorized?: () => void) {
    this.token = token
    this.onUnauthorized = onUnauthorized
  }

  private expire(): void {
    if (this.invalidated) return
    this.invalidated = true
    this.csrfToken = ''
    this.onUnauthorized?.()
  }

  private async request<T>(path: string, options: RequestOptions = {}): Promise<T> {
    if (this.invalidated) throw new ApiError(401, 'unauthenticated', '身份已失效，请重新连接')
    const headers: Record<string, string> = { Accept: 'application/json' }
    if (this.token) headers.Authorization = `Bearer ${this.token}`
    const method = options.method ?? 'GET'
    if (this.csrfToken && !['GET', 'HEAD', 'OPTIONS'].includes(method)) headers['X-CSRF-Token'] = this.csrfToken
    if (options.body !== undefined) headers['Content-Type'] = 'application/json; charset=utf-8'
    if (options.rawBody) headers['Content-Type'] = options.contentType ?? 'application/octet-stream'
    if (options.etag !== undefined) headers['If-Match'] = strongETag(options.etag)
    if (options.ifNoneMatch) headers['If-None-Match'] = '*'
    if (options.idempotencyKey !== undefined) headers['Idempotency-Key'] = options.idempotencyKey
    let response: Response
    try {
      response = await fetch(path, {
        method, headers,
        body: options.rawBody ?? (options.body === undefined ? undefined : JSON.stringify(options.body)),
        signal: options.signal, credentials: this.token ? 'omit' : 'same-origin', mode: 'same-origin', redirect: 'error', cache: 'no-store',
      })
    } catch (error) {
      if (isObject(error) && error.name === 'AbortError') throw error
      throw new ApiError(0, 'network_error', '无法连接服务，请检查本地服务和代理后重试；写入请先核对结果')
    }
    // A concurrent 401 invalidates this client's already pending responses too.
    if (response.status === 401) this.expire()
    if (this.invalidated && response.status !== 401) throw new ApiError(401, 'unauthenticated', '身份已失效，请重新连接')
    if (response.ok && options.expectedStatus !== undefined && response.status !== options.expectedStatus) {
      throw new ApiError(502, 'invalid_response', '服务未返回预期的确认状态，请核对操作结果')
    }
    if (response.status === 204 || response.status === 205) return undefined as T
    let payload: unknown
    try {
      const text = await response.text()
      payload = text ? JSON.parse(text) : undefined
    } catch (error) {
      if (isObject(error) && error.name === 'AbortError') throw error
      if (response.ok) throw new ApiError(502, 'invalid_response', '服务响应格式错误，请核对服务状态')
    }
    if (!response.ok) {
      const envelope = isObject(payload) ? payload : {}
      const detail = isObject(envelope.error) ? envelope.error : envelope
      const code = typeof detail.code === 'string' ? detail.code : `http_${response.status}`
      const message = typeof detail.message === 'string' ? detail.message : `请求失败（HTTP ${response.status}），请核对服务状态`
      if (options.schemaFamily) {
        const family = isObject(envelope.publication) && typeof envelope.publication.id === 'string' && typeof envelope.publication.rootId === 'string' && Array.isArray(envelope.publication.members)
          ? envelope.publication as unknown as SchemaFamilyPublication : undefined
        throw new SchemaFamilyApiError(response.status, code, message, family)
      }
      const publication = isObject(envelope.publication) && typeof envelope.publication.id === 'string'
        ? envelope.publication as unknown as Publication : undefined
      throw new ApiError(response.status, code, message, publication)
    }
    if (this.invalidated) throw new ApiError(401, 'unauthenticated', '身份已失效，请重新连接')
    if (payload === undefined) throw new ApiError(502, 'invalid_response', '服务未返回预期数据，请核对结果')
    return payload as T
  }

  setCSRFToken(token: string): void { this.csrfToken = token }
  helpStatus(signal?: AbortSignal): Promise<HelpStatus> { return this.request('/api/metadata/help', { signal }) }
  askHelp(question: string, revision: string, signal?: AbortSignal): Promise<HelpAnswer> { return this.request('/api/metadata/help/ask', { method: 'POST', body: { question, revision }, signal }) }
  suggestSchema(prompt: string, signal?: AbortSignal): Promise<SchemaSuggestion> {
    return this.request('/api/metadata/schema-suggestions', { method: 'POST', body: { prompt }, signal })
  }
  suggestSchemaBundle(prompt: string, signal?: AbortSignal): Promise<SchemaBundleSuggestion> {
    return this.request('/api/metadata/schema-suggestions', { method: 'POST', body: { prompt, scope: 'bundle' }, signal })
  }
  semanticSearch(input: SemanticRequest, signal?: AbortSignal): Promise<SemanticResult> { return this.request('/api/data/semantic-search', { method: 'POST', body: input, signal }) }
  askKnowledge(input: SemanticRequest, signal?: AbortSignal): Promise<KnowledgeAnswer> { return this.request('/api/data/knowledge/ask', { method: 'POST', body: input, signal }) }
  executionCapabilities(signal?: AbortSignal): Promise<ExecutionCapabilities> { return this.request('/api/execution/capabilities', { signal }) }
  invoke(definitionId: string, input: Values, idempotencyKey: string, signal?: AbortSignal): Promise<Invocation> {
    return this.request('/api/execution/invocations', { method: 'POST', body: { definitionId, input }, idempotencyKey, signal })
  }
  invokeDraft(definitionId: string, input: Values, draftEtag: string, idempotencyKey: string, signal?: AbortSignal): Promise<Invocation> {
    return this.request('/api/execution/invocations', { method: 'POST', body: { definitionId, input, draftEtag }, idempotencyKey, signal })
  }
  getInvocation(id: string, signal?: AbortSignal): Promise<Invocation> { return this.request(`/api/execution/invocations/${encodeURIComponent(id)}`, { signal }) }
  invokeAsync(definitionId: string, input: Values, idempotencyKey: string, signal?: AbortSignal): Promise<Invocation> {
    return this.request('/api/execution/invocations', { method: 'POST', body: { definitionId, input, async: true }, idempotencyKey, signal })
  }
  listInvocations(cursor?: string, signal?: AbortSignal): Promise<InvocationPage> {
    return this.request(`/api/execution/invocations${cursor ? '?cursor=' + encodeURIComponent(cursor) : ''}`, { signal })
  }
  cancelInvocation(id: string, signal?: AbortSignal): Promise<Invocation> {
    return this.request(`/api/execution/invocations/${encodeURIComponent(id)}`, { method: 'DELETE', signal })
  }
  createSchedule(body: ScheduleRequest, idempotencyKey: string, signal?: AbortSignal): Promise<ScheduleSummary> {
    return this.request('/api/execution/schedules', { method: 'POST', body, idempotencyKey, signal })
  }
  listSchedules(signal?: AbortSignal): Promise<{ data: ScheduleSummary[] }> {
    return this.request('/api/execution/schedules', { signal })
  }
  stopSchedule(id: string, signal?: AbortSignal): Promise<void> {
    return this.request(`/api/execution/schedules/${encodeURIComponent(id)}`, { method: 'DELETE', signal })
  }
  sourceTools(definitionId: string, runtime: ScriptRuntime, operation: 'check' | 'format', signal?: AbortSignal): Promise<SourceToolResult> {
    return this.request('/api/execution/source-tools', { method: 'POST', body: { definitionId, runtime, operation }, signal })
  }
  private async readSession(path: string, options: RequestOptions = {}): Promise<Session> {
    const session = await this.request<Session>(path, options)
    this.setCSRFToken(session.csrfToken)
    return session
  }
  login(input: LoginRequest): Promise<Session> {
    return this.readSession('/api/metadata/auth/login', { method: 'POST', body: input })
  }
  getSession(signal?: AbortSignal): Promise<Session> { return this.readSession('/api/metadata/auth/session', { signal }) }
  async logout(): Promise<void> {
    if (this.token) return
    await this.request<void>('/api/metadata/auth/logout', { method: 'POST' })
    this.expire()
  }
  changePassword(currentPassword: string, password: string): Promise<Session> {
    return this.readSession('/api/metadata/auth/password', { method: 'PUT', body: { currentPassword, password } })
  }

  listConnections(signal?: AbortSignal): Promise<ConnectionDirectory> { return this.request('/api/metadata/auth/connections', { signal }) }
  createConnection(input: CreateConnection, signal?: AbortSignal): Promise<CreatedConnection> {
    return this.request('/api/metadata/auth/connections', { method: 'POST', body: input, signal })
  }
  revokeConnection(id: string, signal?: AbortSignal): Promise<void> {
    return this.request(`/api/metadata/auth/connections/${encodeURIComponent(id)}`, { method: 'DELETE', signal })
  }
  previewOAuth(input: OAuthAuthorization, signal?: AbortSignal): Promise<OAuthPreview> {
    return this.request('/api/metadata/auth/oauth/preview', { method: 'POST', body: input, signal })
  }
  authorizeOAuth(input: OAuthAuthorization, approve: boolean, signal?: AbortSignal): Promise<{ redirectUri: string }> {
    return this.request('/api/metadata/auth/oauth/authorize', { method: 'POST', body: { ...input, approve }, signal })
  }

  async listUsers(signal?: AbortSignal): Promise<User[]> {
    return (await this.request<{ data: User[] }>('/api/metadata/admin/users', { signal })).data
  }
  createUser(input: UserInput): Promise<User> { return this.request('/api/metadata/admin/users', { method: 'POST', body: input }) }
  updateUser(id: string, input: UserInput, etag: string): Promise<User> {
    return this.request(`/api/metadata/admin/users/${encodeURIComponent(id)}`, { method: 'PUT', body: input, etag })
  }
  async listRoles(signal?: AbortSignal): Promise<Role[]> {
    return (await this.request<{ data: Role[] }>('/api/metadata/admin/roles', { signal })).data
  }
  createRole(input: RoleInput): Promise<Role> { return this.request('/api/metadata/admin/roles', { method: 'POST', body: input }) }
  updateRole(id: string, input: RoleInput, etag: string): Promise<Role> {
    return this.request(`/api/metadata/admin/roles/${encodeURIComponent(id)}`, { method: 'PUT', body: input, etag })
  }
  async listUserGroups(signal?: AbortSignal): Promise<UserGroup[]> {
    return (await this.request<{ data: UserGroup[] }>('/api/metadata/admin/user-groups', { signal })).data
  }
  createUserGroup(input: UserGroupInput): Promise<UserGroup> {
    return this.request('/api/metadata/admin/user-groups', { method: 'POST', body: input })
  }
  updateUserGroup(id: string, input: UserGroupInput, etag: string): Promise<UserGroup> {
    return this.request(`/api/metadata/admin/user-groups/${encodeURIComponent(id)}`, { method: 'PUT', body: input, etag })
  }
  getPolicy(signal?: AbortSignal): Promise<PolicyRecord> { return this.request('/api/metadata/admin/policy', { signal }) }
  savePolicy(policy: PermissionPolicy, etag: string): Promise<PolicyRecord> {
    return this.request('/api/metadata/admin/policy', { method: 'PUT', body: policy, etag })
  }
  publishPolicy(etag: string): Promise<PolicyRecord> {
    return this.request('/api/metadata/admin/policy/publish', { method: 'POST', etag })
  }
  discardPolicyDraft(etag: string): Promise<PolicyRecord> {
    return this.request('/api/metadata/admin/policy/draft', { method: 'DELETE', etag })
  }
  simulatePolicy(input: SimulationRequest, signal?: AbortSignal): Promise<SimulationResult> {
    return this.request('/api/metadata/admin/simulate', { method: 'POST', body: input, signal })
  }
  async listAudit(signal?: AbortSignal): Promise<AuditRecord[]> {
    return (await this.request<{ data: AuditRecord[] }>('/api/metadata/admin/audit', { signal })).data
  }

  private async listAll<T>(path: string, params: URLSearchParams, signal?: AbortSignal): Promise<T[]> {
    const data: T[] = []
    const cursors = new Set<string>()
    params.set('limit', '200')
    for (let page = 0; page < 100; page++) {
      const result = await this.request<Page<T>>(`${path}?${params}`, { signal })
      if (!isObject(result) || !Array.isArray(result.data) || typeof result.hasMore !== 'boolean') {
        throw new ApiError(502, 'invalid_response', '目录分页响应格式错误')
      }
      data.push(...result.data)
      if (data.length > 20000) throw new ApiError(422, 'pagination_budget', '目录超过当前读取预算，请缩小分类或类型范围')
      if (!result.hasMore) return data
      if (!result.nextCursor || cursors.has(result.nextCursor)) throw new ApiError(502, 'invalid_pagination', '目录续页标记缺失或重复，无法安全读取完整目录')
      cursors.add(result.nextCursor)
      params.set('after', result.nextCursor)
    }
    throw new ApiError(422, 'pagination_budget', '目录超过当前读取预算，请缩小分类或类型范围')
  }

  listCategories(signal?: AbortSignal): Promise<Organization[]> {
    return this.listAll('/api/metadata/categories', new URLSearchParams(), signal)
  }
  listGroups(categoryId: string, signal?: AbortSignal): Promise<Organization[]> {
    return this.listAll('/api/metadata/groups', new URLSearchParams({ categoryId }), signal)
  }
  listDefinitions(filters: DefinitionFilters = {}, signal?: AbortSignal): Promise<DefinitionRecord[]> {
    const params = new URLSearchParams()
    for (const [key, value] of Object.entries(filters)) if (value) params.set(key, value)
    return this.listAll('/api/metadata/definitions', params, signal)
  }
  getCurrent(id: string, signal?: AbortSignal): Promise<DefinitionRecord> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}`, { signal })
  }
  getDraft(id: string, signal?: AbortSignal): Promise<DefinitionRecord> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/draft`, { signal })
  }
  definitionDependencies(id: string, view: 'current' | 'draft', signal?: AbortSignal): Promise<DefinitionDependencyImpact> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/dependencies?view=${view}`, { signal })
  }
  async schemaLinks(schemaId: string, signal?: AbortSignal, includeContexts = false): Promise<SchemaLink[]> {
    return (await this.request<{ data: SchemaLink[] }>(`/api/metadata/schemas/${encodeURIComponent(schemaId)}/links${includeContexts ? '?includeContexts=true' : ''}`, { signal })).data
  }
  createCategory(name: string): Promise<Organization> {
    return this.request('/api/metadata/categories', { method: 'POST', body: { name } })
  }
  createGroup(categoryId: string, name: string): Promise<Organization> {
    return this.request('/api/metadata/groups', { method: 'POST', body: { categoryId, name } })
  }
  renameOrganization(kind: 'categories' | 'groups', organization: Organization, name: string): Promise<Organization> {
    return this.request(`/api/metadata/${kind}/${encodeURIComponent(organization.id)}`, { method: 'PUT', body: { name, previousName: organization.name } })
  }
  deleteOrganization(kind: 'categories' | 'groups', organization: Organization): Promise<void> {
    const query = new URLSearchParams({ previousName: organization.name })
    return this.request(`/api/metadata/${kind}/${encodeURIComponent(organization.id)}?${query}`, { method: 'DELETE' })
  }
  async listSQLiteSources(signal: AbortSignal) {
    return (await this.request<{ data: { id: string; name: string }[] }>('/api/data/sqlite-sources', { signal })).data
  }
  async listSQLiteTables(id: string, signal: AbortSignal) {
    return (await this.request<{ data: { name: string }[] }>(`/api/data/sqlite-sources/${encodeURIComponent(id)}/tables`, { signal })).data
  }
  previewSQLite(id: string, table: string, signal: AbortSignal) {
    return this.request<Pick<SourceQueryResult, 'columns' | 'rows' | 'hasMore'>>(`/api/data/sqlite-sources/${encodeURIComponent(id)}/preview?${new URLSearchParams({ table })}`, { signal })
  }
  listDataSources(signal?: AbortSignal, selectable?: false): Promise<DataSource[]>
  listDataSources(signal: AbortSignal | undefined, selectable: true): Promise<MappingSource[]>
  async listDataSources(signal?: AbortSignal, selectable = false): Promise<MappingSource[]> {
    return (await this.request<Page<MappingSource>>(`/api/data/sources${selectable ? '?view=select' : ''}`, { signal })).data
  }
  async listSourceVersions(signal?: AbortSignal): Promise<SourceVersionOption[]> {
    return (await this.request<Page<SourceVersionOption>>('/api/data/source-versions', { signal })).data
  }
  getSchemaStorageMapping(schemaId: string, signal?: AbortSignal): Promise<SchemaStorageMapping> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/storage-mapping`, { signal })
  }
  createDataSource(input: DataSourceInput): Promise<DataSource> {
    return this.request('/api/data/sources', { method: 'POST', body: input })
  }
  getDataSource(id: string, signal?: AbortSignal): Promise<DataSource> {
    return this.request(`/api/data/sources/${encodeURIComponent(id)}`, { signal })
  }
  getSourceOverview(id: string, signal?: AbortSignal): Promise<SourceOverview> {
    return this.request(`/api/data/sources/${encodeURIComponent(id)}/overview`, { signal })
  }
  queryDataSource(id: string, sql: string, etag: string, signal?: AbortSignal, limit?: number): Promise<SourceQueryResult> {
    return this.request(`/api/data/sources/${encodeURIComponent(id)}/query`, { method: 'POST', body: { sql, ...(limit !== undefined ? { limit } : {}) }, etag, signal })
  }
  analyzeSourceSQL(id: string, sql: string, etag: string, signal?: AbortSignal, limit?: number): Promise<SourceSQLToolResult> {
    return this.request(`/api/data/sources/${encodeURIComponent(id)}/sql/analyze`, { method: 'POST', body: { sql, ...(limit !== undefined ? { limit } : {}) }, etag, signal })
  }
  formatSourceSQL(id: string, sql: string, etag: string, signal?: AbortSignal, limit?: number): Promise<SourceSQLToolResult> {
    return this.request(`/api/data/sources/${encodeURIComponent(id)}/sql/format`, { method: 'POST', body: { sql, ...(limit !== undefined ? { limit } : {}) }, etag, signal })
  }
  updateDataSource(id: string, input: DataSourceInput, etag: string): Promise<DataSource> {
    return this.request(`/api/data/sources/${encodeURIComponent(id)}`, { method: 'PUT', body: input, etag })
  }
  testDataSource(id: string, input?: DataSourceInput, etag?: string): Promise<SourceTestResult> {
    return this.request(`/api/data/sources/${encodeURIComponent(id)}/test`, { method: 'POST', body: input, etag })
  }
  testDataSourceInput(input: DataSourceInput): Promise<SourceTestResult> {
    return this.request('/api/data/sources/test', { method: 'POST', body: input })
  }
  async listSourceTables(id: string, namespace = '', signal?: AbortSignal): Promise<SourceTableInfo[]> {
    const params = new URLSearchParams()
    if (namespace) params.set('namespace', namespace)
    return (await this.request<Page<SourceTableInfo>>(`/api/data/sources/${encodeURIComponent(id)}/tables?${params}`, { signal })).data
  }
  inspectSourceTable(id: string, table: string, namespace = '', signal?: AbortSignal): Promise<SourceTable> {
    const params = new URLSearchParams()
    if (namespace) params.set('namespace', namespace)
    return this.request(`/api/data/sources/${encodeURIComponent(id)}/tables/${encodeURIComponent(table)}?${params}`, { signal })
  }
  createDefinition(definition: DefinitionInput): Promise<DefinitionRecord> {
    return this.request('/api/metadata/definitions', { method: 'POST', body: definitionRequest(definition) })
  }
  saveDraft(id: string, definition: DefinitionInput, etag: string): Promise<DefinitionRecord> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/draft`, { method: 'PUT', body: definitionRequest(definition), etag })
  }
  preview(id: string): Promise<Preview> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/preview`, { method: 'POST' })
  }
  publish(id: string, etag: string): Promise<Publication> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/publish`, { method: 'POST', etag })
  }
  previewSchemaFamily(id: string, etag: string, signal?: AbortSignal): Promise<SchemaFamilyPreview> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/family-preview`, { method: 'POST', etag, signal, schemaFamily: true })
  }
  publishSchemaFamily(id: string, draftETag: string, planETag: string): Promise<SchemaFamilyPublication> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/family-publish`, { method: 'POST', etag: draftETag, body: { planETag }, schemaFamily: true })
  }
  getSchemaFamilyPublication(id: string, signal?: AbortSignal): Promise<SchemaFamilyPublication> {
    return this.request(`/api/metadata/schema-family-publications/${encodeURIComponent(id)}`, { signal, schemaFamily: true })
  }
  lookupSchemaFamilyPublication(id: string, planETag: string, signal?: AbortSignal): Promise<SchemaFamilyPublication> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/family-publication?planETag=${encodeURIComponent(planETag)}`, { signal, schemaFamily: true })
  }
  resumeSchemaFamilyPublication(id: string, planETag: string): Promise<SchemaFamilyPublication> {
    return this.request(`/api/metadata/schema-family-publications/${encodeURIComponent(id)}/resume`, { method: 'POST', etag: planETag, schemaFamily: true })
  }
  previewDraftDeletion(id: string, etag: string): Promise<void> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/delete-preview`, { etag, expectedStatus: 204 })
  }
  deleteUnpublishedDraft(id: string, etag: string): Promise<void> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}`, { method: 'DELETE', etag, expectedStatus: 204 })
  }
  discardDraft(id: string, etag: string): Promise<void> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/draft`, { method: 'DELETE', etag })
  }
  previewCallableLifecycle(id: string, action: 'disable' | 'restore', etag: string): Promise<{ definitionId: string; targetStatus: 'active' | 'disabled' }> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/${action}-preview`, { etag })
  }
  setCallableLifecycle(id: string, action: 'disable' | 'restore', etag: string): Promise<DefinitionRecord> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/${action}`, { method: 'POST', etag })
  }
  checkStorageState(id: string, status: 'active' | 'disabled', etag: string, signal: AbortSignal): Promise<{ definitionId: string; targetStatus: string; storageStatus: 'ready' | 'lifecycle_paused' }> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/storage-recovery?status=${status}`, { etag, signal })
  }
  recoverStorageState(id: string, status: 'active' | 'disabled', etag: string, signal: AbortSignal): Promise<DefinitionRecord> {
    return this.request(`/api/metadata/definitions/${encodeURIComponent(id)}/storage-recovery?status=${status}`, { method: 'POST', etag, signal })
  }
  getPublication(id: string, signal?: AbortSignal): Promise<Publication> {
    return this.request(`/api/metadata/publications/${encodeURIComponent(id)}`, { signal })
  }
  query(spec: QuerySpec, signal?: AbortSignal): Promise<QueryResult> {
    return this.request('/api/data/query', { method: 'POST', body: spec, signal })
  }
  listSavedQueries(cursor?: string, signal?: AbortSignal, shared = false, fieldFilter?: { definitionId: string; fieldId: string }): Promise<Page<SavedQuerySummary>> {
    const params = new URLSearchParams({ limit: '20' })
    if (cursor) params.set('cursor', cursor)
    if (shared) params.set('scope', 'shared')
    if (fieldFilter) {
      params.set('definitionId', fieldFilter.definitionId)
      params.set('fieldId', fieldFilter.fieldId)
    }
    return this.request(`/api/data/saved-queries?${params}`, { signal })
  }
  getSavedQuery(id: string, signal?: AbortSignal): Promise<SavedQuery> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}`, { signal })
  }
  compileSavedQuery(text: string, defaultCategoryId: string, signal?: AbortSignal): Promise<SavedQueryTemplate> {
    return this.request('/api/data/saved-queries/compile', { method: 'POST', body: { text, defaultCategoryId }, signal })
  }
  createSavedQuery(input: SavedQueryInput, signal?: AbortSignal): Promise<SavedQuery> {
    return this.request('/api/data/saved-queries', { method: 'POST', body: input, signal })
  }
  updateSavedQuery(id: string, input: SavedQueryInput, etag: string, signal?: AbortSignal): Promise<SavedQuery> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}`, { method: 'PUT', body: input, etag, signal })
  }
  previewSavedQueryReplacement(id: string, fromFieldId: string, toFieldId: string, etag: string, signal?: AbortSignal, nodeId?: string): Promise<SavedQueryInput> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}/replace-field-preview`, {
      method: 'POST', body: { fromFieldId, toFieldId, ...(nodeId ? { nodeId } : {}) }, etag, signal,
    })
  }
  replaceSavedQueryBatch(input: { schemaId: string; fromFieldId: string; toFieldId: string; items: { id: string; etag: string; nodeId?: string }[] }, preview: boolean, signal?: AbortSignal): Promise<Page<SavedQuerySummary>> {
    return this.request(`/api/data/saved-queries/replace-fields${preview ? '/preview' : ''}`, { method: 'POST', body: input, signal })
  }
  shareSavedQuery(id: string, groupId: string, etag: string, signal?: AbortSignal): Promise<void> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}/sharing`, { method: 'PUT', body: { groupId }, etag, signal })
  }
  savedQuerySnapshot(id: string, signal?: AbortSignal): Promise<SavedQuerySnapshot | null> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}/snapshot`, { signal })
  }
  createSavedQuerySnapshot(id: string, parameters: Values, intervalMinutes: number, etag: string, signal?: AbortSignal): Promise<SavedQuerySnapshot> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}/snapshot`, { method: 'POST', body: { parameters, intervalMinutes }, etag, signal })
  }
  deleteSavedQuerySnapshot(id: string, configId: string, signal?: AbortSignal): Promise<void> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}/snapshot`, { method: 'DELETE', etag: configId, signal })
  }
  savedQuerySnapshotResult(id: string, signal?: AbortSignal): Promise<QueryResult> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}/snapshot/result`, { signal })
  }
  deleteSavedQuery(id: string, etag: string, signal?: AbortSignal): Promise<void> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}`, { method: 'DELETE', etag, signal })
  }
  executeSavedQuery(id: string, parameters: Values, cursor?: string, signal?: AbortSignal): Promise<QueryResult> {
    return this.request(`/api/data/saved-queries/${encodeURIComponent(id)}/execute`, { method: 'POST', body: { parameters, ...(cursor ? { cursor } : {}) }, signal })
  }
  writeCapabilities(schemaId: string, signal?: AbortSignal): Promise<WriteCapabilities> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/write-capabilities`, { signal })
  }
  upsertInstance(schemaId: string, input: UpsertRequest, etag?: string, signal?: AbortSignal): Promise<WriteResult> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/upsert`, { method: 'POST', body: input, etag, signal })
  }
  bulkWrite(schemaId: string, operation: Extract<WriteOperation, `bulk_${string}`>, input: BulkWriteRequest, signal?: AbortSignal): Promise<BulkWriteResult> {
    const path = { bulk_create: 'bulk-create', bulk_update: 'bulk-update', bulk_delete: 'bulk-delete', bulk_upsert: 'bulk-upsert' }[operation]
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${path}`, { method: 'POST', body: input, signal })
  }
  rebuildSearchIndex(schemaId: string, etag: string): Promise<{ schemaId: string; status: string }> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/search-index/rebuild`, { method: 'POST', etag, body: {} })
  }
  search(input: FulltextSearchRequest, signal?: AbortSignal): Promise<FulltextSearchResult> {
    return this.request('/api/data/search', { method: 'POST', body: input, signal })
  }
  queryContext(filters: { categoryId?: string; schemaId?: string; search?: string; cursor?: string; limit?: number }, signal?: AbortSignal): Promise<QueryContext> {
    const params = new URLSearchParams()
    for (const [key, value] of Object.entries(filters)) if (value !== undefined && value !== '') params.set(key, String(value))
    return this.request(`/api/data/query/context?${params}`, { signal })
  }
  analyzeOntologySQL(request: OntologySQLRequest, signal?: AbortSignal): Promise<OntologySQLAnalysis> {
    return this.request('/api/data/query/ontology-sql/analyze', { method: 'POST', body: request, signal })
  }
  completeOntologySQL(request: OntologySQLRequest, signal?: AbortSignal): Promise<OntologySQLCompletions> {
    return this.request('/api/data/query/ontology-sql/complete', { method: 'POST', body: request, signal })
  }
  formatOntologySQL(request: OntologySQLRequest, signal?: AbortSignal): Promise<OntologySQLFormat> {
    return this.request('/api/data/query/ontology-sql/format', { method: 'POST', body: request, signal })
  }
  queryOntologySQL(request: OntologySQLRequest, signal?: AbortSignal): Promise<OntologySQLResult> {
    return this.request('/api/data/query/ontology-sql', { method: 'POST', body: request, signal })
  }
  planOntologySQLPaths(request: QueryPathsRequest, signal?: AbortSignal): Promise<QueryPathsResult> {
    return this.request('/api/data/query/ontology-sql/paths', { method: 'POST', body: request, signal })
  }
  insertOntologySQLField(request: QueryFieldInsertionRequest, signal?: AbortSignal): Promise<QueryFieldInsertionResult> {
    return this.request('/api/data/query/ontology-sql/insert-field', { method: 'POST', body: request, signal })
  }
  listLinkInstances(linkId: string, direction: 'out' | 'in', instanceId: string, cursor?: string, signal?: AbortSignal, contextId?: string, temporal?: { asOf?: string; allIntervals?: boolean }): Promise<LinkInstancePage> {
    const params = new URLSearchParams({ direction, instanceId, limit: '100' })
    if (contextId) params.set('contextId', contextId)
    if (cursor) params.set('cursor', cursor)
    if (temporal?.asOf) params.set('asOf', temporal.asOf)
    if (temporal?.allIntervals) params.set('allIntervals', 'true')
    return this.request(`/api/data/links/${encodeURIComponent(linkId)}/instances?${params}`, { signal })
  }
  linkOrder(linkId: string, sourceId: string, cursor?: string, signal?: AbortSignal, direction: 'asc' | 'desc' = 'asc'): Promise<LinkOrderPage> {
    const params = new URLSearchParams({ sourceId, direction, limit: '25' })
    if (cursor) params.set('cursor', cursor)
    return this.request(`/api/data/links/${encodeURIComponent(linkId)}/order?${params}`, { signal })
  }
  changeLinkOrder(linkId: string, etag: string, change: LinkOrderChange): Promise<LinkOrderResult> {
    return this.request(`/api/data/links/${encodeURIComponent(linkId)}/order`, { method: change.edgeId ? 'PUT' : 'POST', etag, body: change })
  }
  linkWriteCapabilities(linkId: string, signal?: AbortSignal): Promise<LinkWriteCapabilities> {
    return this.request(`/api/data/links/${encodeURIComponent(linkId)}/write-capabilities`, { signal })
  }
  createLinkInstance(linkId: string, sourceId: string, targetId: string, contextId?: string, values?: LinkValues, validity?: LinkValidity): Promise<LinkInstance> {
    return this.request(`/api/data/links/${encodeURIComponent(linkId)}/instances`, { method: 'POST', body: { sourceId, targetId, ...(values ? { values } : {}), ...(contextId ? { contextId } : {}), ...validity } })
  }
  updateLinkValidity(edge: LinkInstance, validity: LinkValidity): Promise<LinkInstance> {
    return this.request(`/api/data/links/${encodeURIComponent(edge.linkId)}/instances/${encodeURIComponent(edge.id)}/validity`, { method: 'PUT', etag: edge.etag, body: validity })
  }
  linkNeighborhood(linkId: string, instanceId: string, direction: 'out' | 'in', depth: number, signal?: AbortSignal, additionalLinkIds: string[] = [], contextId?: string, targetInstanceId?: string): Promise<LinkNeighborhood> {
    const params = new URLSearchParams({ instanceId, direction, depth: String(depth), limit: '40' })
    if (contextId) params.set('contextId', contextId)
    if (targetInstanceId) params.set('targetInstanceId', targetInstanceId)
    for (const id of additionalLinkIds) params.append('additionalLinkId', id)
    return this.request(`/api/data/links/${encodeURIComponent(linkId)}/neighborhood?${params}`, { signal })
  }
  instancePath(linkId: string, query: {
    schemaId: string; instanceId: string; targetSchemaId: string; targetInstanceId: string
    direction: 'out' | 'in'; depth: number; additionalLinkIds: string[]
  }, signal?: AbortSignal): Promise<InstancePath> {
    const { additionalLinkIds, depth, ...endpoints } = query
    const params = new URLSearchParams({ ...endpoints, depth: String(depth) })
    for (const id of additionalLinkIds) params.append('additionalLinkId', id)
    return this.request(`/api/data/links/${encodeURIComponent(linkId)}/instance-path?${params}`, { signal })
  }
  replaceLinkValues(edge: LinkInstance, values: LinkValues, contextId?: string): Promise<LinkInstance> {
    const scope = contextId ? `?contextId=${encodeURIComponent(contextId)}` : ''
    return this.request(`/api/data/links/${encodeURIComponent(edge.linkId)}/instances/${encodeURIComponent(edge.id)}/values${scope}`, { method: 'PUT', etag: edge.etag, body: { values } })
  }
  deleteLinkInstance(linkId: string, id: string, etag: string, contextId?: string): Promise<void> {
    return this.request(`/api/data/links/${encodeURIComponent(linkId)}/instances/${encodeURIComponent(id)}${contextId ? `?contextId=${encodeURIComponent(contextId)}` : ''}`, { method: 'DELETE', etag })
  }
  getRecordLifecycle(schemaId: string, id: string, signal?: AbortSignal): Promise<RecordLifecycle> {
    return this.request(this.recordLifecyclePath(schemaId, id) + '?includeLinkEvents=true', { signal })
  }
  listCSVImports(schemaId: string, signal?: AbortSignal): Promise<CSVImportSummary[]> {
    return this.request(`/api/data/csv-imports?schemaId=${encodeURIComponent(schemaId)}`, { signal })
  }
  getCSVImport(id: string): Promise<{ id: string; skipped?: CSVImportSkippedRow[] }> {
    return this.request(`/api/data/csv-imports/${encodeURIComponent(id)}`)
  }
  previewImportFile(schemaId: string, schemaEtag: string, file: File, sheet?: string, signal?: AbortSignal): Promise<ImportPreview> {
    const format = /\.xlsx$/i.test(file.name) ? 'xlsx' : 'csv'
    const query = new URLSearchParams({ format, ...(sheet ? { sheet } : {}) })
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/import-preview?${query}`, { method: 'POST', rawBody: file, contentType: 'application/octet-stream', etag: schemaEtag, signal })
  }
  matchImportValues(schemaId: string, fieldId: string, values: JsonValue[], signal?: AbortSignal): Promise<ImportMatches> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/import-match`, { method: 'POST', body: { fieldId, values }, signal })
  }
  createCSVImport(schemaId: string, schemaEtag: string, chunks: CSVImportRow[][], idempotencyKey: string, multiSource = false, links?: ImportLinkCreate[][]): Promise<unknown> {
    return this.request('/api/data/csv-imports', { method: 'POST', body: { schemaId, schemaEtag, chunks, ...(multiSource && { multiSource }), ...(links?.some(chunk => chunk.length) ? { links } : {}) }, idempotencyKey })
  }
  cancelCSVImport(id: string): Promise<unknown> {
    return this.request(`/api/data/csv-imports/${encodeURIComponent(id)}`, { method: 'DELETE' })
  }
  setCSVImportPaused(id: string, paused: boolean, controlRevision: number): Promise<unknown> {
    return this.request(`/api/data/csv-imports/${encodeURIComponent(id)}/pause`, { method: 'PUT', body: { paused, controlRevision } })
  }
  replaceCSVImportField(id: string, schemaId: string, schemaEtag: string, fromFieldId: string, toFieldId: string, revision: number, controlRevision: number): Promise<unknown> {
    return this.request(`/api/data/csv-imports/${encodeURIComponent(id)}/field-binding`, {
      method: 'PUT', body: { schemaId, schemaEtag, fromFieldId, toFieldId, revision, controlRevision },
    })
  }
  getCSVImportRepair(id: string): Promise<CSVImportRepair> {
    return this.request(`/api/data/csv-imports/${encodeURIComponent(id)}/failed-chunk`)
  }
  repairCSVImport(id: string, revision: number, chunk: CSVImportRow[], links?: ImportLinkCreate[]): Promise<unknown> {
    return this.request(`/api/data/csv-imports/${encodeURIComponent(id)}/failed-chunk`, { method: 'PUT', body: { revision, chunk, ...(links ? { links } : {}) } })
  }
  skipCSVImportRows(id: string, revision: number, skipClientKeys: string[]): Promise<unknown> {
    return this.request(`/api/data/csv-imports/${encodeURIComponent(id)}/failed-chunk`, { method: 'PUT', body: { revision, skipClientKeys } })
  }
  decideStageApproval(schemaId: string, id: string, approvalId: string, decision: 'approve' | 'return', note: string, signal?: AbortSignal, etag?: string): Promise<void> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}`, { method: 'PUT', body: { decision, note }, signal, etag })
  }

  transferStageApproval(schemaId: string, id: string, approvalId: string, etag: string, body: { assignee: string; note: string; idempotencyKey: string }, signal?: AbortSignal): Promise<{ approvalId: string; assignee: string; etag: string }> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}/transfer`, { method: 'POST', etag, body, signal })
  }

  approvalTransfers(schemaId: string, id: string, approvalId: string, signal?: AbortSignal): Promise<{ data: { id: string; actor: string; fromAssignee: string; toAssignee: string; note: string; at: string }[]; hasMore: boolean }> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}/transfers`, { signal })
  }

  remindStageApproval(schemaId: string, id: string, approvalId: string, etag: string, idempotencyKey: string, signal?: AbortSignal): Promise<{ id: string; approvalId: string; at: string; nextAllowedAt: string }> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}/remind`, { method: 'POST', etag, body: { idempotencyKey }, signal })
  }

  stopApprovalReminders(schemaId: string, id: string, approvalId: string, etag: string, signal?: AbortSignal): Promise<void> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}/reminders/stop`, { method: 'POST', etag, signal })
  }

  changeApprovalDelegation(schemaId: string, id: string, approvalId: string, etag: string, body: { operation: 'grant' | 'revoke'; delegateId?: string; expiresAt?: string; note: string; idempotencyKey: string }, signal?: AbortSignal): Promise<{ approvalId: string; etag: string }> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}/delegations`, { method: 'POST', etag, body, signal })
  }

  approvalDelegations(schemaId: string, id: string, approvalId: string, signal?: AbortSignal): Promise<{ data: { id: string; operation: 'grant' | 'revoke'; actor: string; delegateId: string; expiresAt: string; note: string; at: string }[]; hasMore: boolean }> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}/delegations`, { signal })
  }

  recordApprovals(schemaId: string, id: string, signal?: AbortSignal): Promise<{ data: { id: string; etag: string; assignee: string; state: string; submittedAt: string; note?: string; canRemind?: boolean; remindAfter?: string; autoReminder?: { status: string; sent: number; limit: number; nextAt?: string; failureCode?: string; canStop?: boolean }; delegateId?: string; delegateUntil?: string; decidedBy?: string; canDelegate?: boolean; canRevokeDelegation?: boolean; requiresDecisionETag?: boolean }[] }> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/approvals`, { signal })
  }

  transitionRecord(schemaId: string, id: string, transitionId: string, signal?: AbortSignal): Promise<void> {
    return this.request(`${this.recordLifecyclePath(schemaId, id)}/transitions`, { method: 'POST', body: { transitionId }, signal })
  }
  retryRecordCompute(schemaId: string, id: string, runId: string, signal?: AbortSignal): Promise<void> {
    return this.request(`${this.recordLifecyclePath(schemaId, id)}/runs/${encodeURIComponent(runId)}/retry-compute`, { method: 'POST', signal })
  }
  retryRecordNotification(schemaId: string, id: string, runId: string, signal?: AbortSignal): Promise<void> {
    return this.request(`${this.recordLifecyclePath(schemaId, id)}/runs/${encodeURIComponent(runId)}/retry-notification`, { method: 'POST', expectedStatus: 204, signal })
  }
  private recordLifecyclePath(schemaId: string, id: string): string {
    return `/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/lifecycle`
  }
  getInstance(schemaId: string, id: string, signal?: AbortSignal): Promise<Instance> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}`, { signal })
  }
  getDataQuality(schemaId: string, signal?: AbortSignal): Promise<DataQualityCatalog> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/quality`, { signal })
  }
  checkDataQuality(schemaId: string, body: DataQualityCheckRequest, signal?: AbortSignal): Promise<DataQualityCheckResult> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/quality/check`, { method: 'POST', body, signal })
  }
  getRecordHistory(schemaId: string, id: string, cursor?: string, signal?: AbortSignal): Promise<RecordHistoryPage> {
    const query = new URLSearchParams({ limit: '10', ...(cursor ? { cursor } : {}) })
    return this.request(`${this.recordHistoryPath(schemaId, id)}?${query}`, { signal })
  }
  getRecordHistoryDetail(schemaId: string, id: string, revisionId: string, signal?: AbortSignal): Promise<RecordHistoryDetail> {
    return this.request(`${this.recordHistoryPath(schemaId, id)}/${encodeURIComponent(revisionId)}`, { signal })
  }
  restoreRecordHistory(schemaId: string, id: string, revisionId: string, body: RecordHistoryRestoreRequest,
    condition: { etag: string } | { absent: true }, signal?: AbortSignal): Promise<RecordHistoryRestoreResult> {
    return this.request(`${this.recordHistoryPath(schemaId, id)}/${encodeURIComponent(revisionId)}/restore`, {
      method: 'POST', body, ...('etag' in condition ? { etag: condition.etag } : { ifNoneMatch: true }), signal,
    })
  }
  private recordHistoryPath(schemaId: string, id: string): string {
    return `/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/history`
  }
  createInstance(schemaId: string, values: Values, idempotencyKey: string): Promise<Instance> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances`, { method: 'POST', body: { values, idempotencyKey } })
  }
  patchInstance(schemaId: string, id: string, values: Values, etag: string): Promise<Instance> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}`, { method: 'PATCH', body: { values }, etag })
  }
  deleteInstance(schemaId: string, id: string, etag: string): Promise<void> {
    return this.request(`/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}`, { method: 'DELETE', etag })
  }
  private cascadePath(schemaId: string, id: string) {
    return `/api/data/schemas/${encodeURIComponent(schemaId)}/instances/${encodeURIComponent(id)}/cascade-delete`
  }
  previewCascadeDelete(schemaId: string, id: string, etag: string, signal?: AbortSignal): Promise<CascadeDeletePreview> {
    return this.request(this.cascadePath(schemaId, id) + '/preview', { method: 'POST', body: {}, etag: etag ?? '', expectedStatus: 200, signal })
  }
  cascadeDelete(schemaId: string, id: string, etag: string, { idempotencyKey, confirmation }: CascadeDeleteRequest): Promise<CascadeDeleteResult> {
    return this.request(this.cascadePath(schemaId, id), { method: 'POST', body: { idempotencyKey, confirmation }, etag: etag ?? '', expectedStatus: 200 })
  }
  cascadeDeleteStatus(schemaId: string, id: string, etag: string, { idempotencyKey, confirmation }: CascadeDeleteRequest): Promise<CascadeDeleteResult> {
    return this.request(this.cascadePath(schemaId, id) + '/status', { method: 'POST', body: { idempotencyKey, confirmation }, etag: etag ?? '', expectedStatus: 200 })
  }
  previewCascadeDeleteBatch(schemaId: string, id: string, etag: string, signal?: AbortSignal): Promise<CascadeDeletePreview> {
    return this.request(this.cascadePath(schemaId, id) + '/batch/preview', { method: 'POST', body: {}, etag: etag ?? '', expectedStatus: 200, signal })
  }
  cascadeDeleteBatch(schemaId: string, id: string, etag: string, { idempotencyKey, confirmation }: CascadeDeleteRequest): Promise<CascadeDeleteResult> {
    return this.request(this.cascadePath(schemaId, id) + '/batch', { method: 'POST', body: { idempotencyKey, confirmation }, etag: etag ?? '', expectedStatus: 200 })
  }
  cascadeDeleteBatchStatus(schemaId: string, id: string, etag: string, { idempotencyKey, confirmation }: CascadeDeleteRequest): Promise<CascadeDeleteResult> {
    return this.request(this.cascadePath(schemaId, id) + '/batch/status', { method: 'POST', body: { idempotencyKey, confirmation }, etag: etag ?? '', expectedStatus: 200 })
  }
  metadataCapabilities(signal?: AbortSignal): Promise<MetadataCapabilities> { return this.request('/api/metadata/capabilities', { signal }) }
  dataCapabilities(signal?: AbortSignal): Promise<DataCapabilities> { return this.request('/api/data/capabilities', { signal }) }
}
