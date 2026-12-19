import { useEffect, useId, useRef, useState } from 'react'
import { ArrowRight, Check, Link2, LoaderCircle, Plus, RefreshCw, Trash2 } from 'lucide-react'
import { Dialog } from '../../components/Dialog'
import { ApiClient, ApiError } from '../../lib/api'
import type { DefinitionRecord, Instance, LinkInstance, LinkProperty, LinkValues, LinkWriteCapabilities, LinkInstancePage, LinkOrderPage, LinkOrderItem, QueryResult, QuerySpec, SchemaLink } from '../../lib/types'
import { availableOperators, compileQuery, errorMessage, newCondition, newGroup, propertyValueText } from './query'
import type { QueryEditor } from './query'
import { LinkContextSelector } from './LinkContextSelector'
import { ValueInput } from './InstanceDialog'
import { QueryTime, TemporalFields, temporalTime, linkValidity } from './temporal'

function permissionMessage(message: string) {
  return `${message}。请管理员在“用户与权限”中检查此 Link 的关系操作权限，以及两端对象的实例访问权限。`
}

export function RelatedInstances({ api, schema, instanceId, onClose, onForbidden }: {
  api: ApiClient
  schema: DefinitionRecord
  instanceId: string
  onClose: () => void
  onForbidden: (message: string) => void
}) {
  const [links, setLinks] = useState<SchemaLink[]>([])
  const [selected, setSelected] = useState('')
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [writing, setWriting] = useState(false)
  useEffect(() => {
    const controller = new AbortController()
    setLoading(true); setLinks([]); setError('')
    api.schemaLinks(schema.definition.id, controller.signal, true).then((items) => {
      if (!controller.signal.aborted) { setLinks(items); setSelected(items[0] ? `${items[0].linkRef.id}:${items[0].direction}` : '') }
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) {
        setError(errorMessage(cause))
        if (cause instanceof ApiError && [401, 403].includes(cause.status)) onForbidden(cause.message)
      }
    }).finally(() => { if (!controller.signal.aborted) setLoading(false) })
    return () => controller.abort()
  }, [api, schema.definition.id, onForbidden])
  const navigation = links.find((item) => `${item.linkRef.id}:${item.direction}` === selected)
  return <Dialog title="关联数据" description={`从“${schema.definition.name}”的当前实例出发，查询与它关联的真实对象。`} wide closeDisabled={writing} onClose={() => { if (!writing) onClose() }}>
    <div className="query-related-content">
      <div className="query-related-origin"><span className="badge">{schema.definition.name}</span><code>{instanceId}</code></div>
      {loading ? <p className="muted"><LoaderCircle size={15} className="query-spin" />正在读取可用关系…</p>
        : error ? <div className="notice notice-error" role="alert">{error}</div>
          : !links.length ? <div className="empty-state"><Link2 size={28} /><h3>此对象暂无可见的生效关系</h3><p className="muted">在模型管理中配置并发布 Link 后，再从这里查询。</p></div>
            : <><label className="field">查询关系<select aria-label="查询关系" value={selected} disabled={writing} onChange={(event) => setSelected(event.target.value)}>{links.map((item) => <option key={`${item.linkRef.id}:${item.direction}`} value={`${item.linkRef.id}:${item.direction}`}>{item.name} · {item.direction === 'out' ? '正向' : '反向'} · {item.cardinality}{item.requiredOwner ? ' · 强制归属' : ''}</option>)}</select></label>
              {navigation && <LinkContextSelector key={selected} api={api} schemaId={navigation.contextSchemaId} disabled={writing}>
                {contextId => <RelationshipWorkspace api={api} navigation={navigation} instanceId={instanceId} contextId={contextId} onForbidden={onForbidden} onWriting={setWriting} />}
              </LinkContextSelector>}</>}
    </div>
  </Dialog>
}

function RelationshipWorkspace({ api, navigation, instanceId, contextId, onForbidden, onWriting }: {
  api: ApiClient
  contextId?: string
  navigation: SchemaLink
  instanceId: string
  onForbidden: (message: string) => void
  onWriting: (busy: boolean) => void
}) {
  const [model, setModel] = useState<{ link: DefinitionRecord; target: DefinitionRecord }>()
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  useEffect(() => {
    const controller = new AbortController()
    setLoading(true); setError(''); setModel(undefined)
    Promise.all([api.getCurrent(navigation.linkRef.id, controller.signal), api.getCurrent(navigation.targetSchemaId, controller.signal)]).then(([link, target]) => {
      if (!controller.signal.aborted) setModel({ link, target })
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) {
        setError(errorMessage(cause))
        if (cause instanceof ApiError && [401, 403].includes(cause.status)) onForbidden(cause.message)
      }
    }).finally(() => { if (!controller.signal.aborted) setLoading(false) })
    return () => controller.abort()
  }, [api, navigation.linkRef.id, navigation.targetSchemaId, onForbidden])
  if (loading) return <p className="muted">正在读取关系映射…</p>
  if (error) return <div className="notice notice-error" role="alert">{error}</div>
  if (!model?.link.definition.link || !model.target.definition.schema) return <div className="notice notice-error" role="alert">关系或对象定义不完整，请重新读取。</div>
  if (!model.link.definition.link.storageBinding) return <div className="notice"><strong>此关系尚未连接关系数据</strong><p>当前只有关系定义。请在关系编辑页选择平台关联表、已有数据库关联表或外键映射，保存并发布后再查询。</p><a href={`#models/${encodeURIComponent(navigation.linkRef.id)}`}>配置“{model.link.definition.name}”</a></div>
  return <RelationshipQuery contextId={contextId} api={api} model={model} navigation={navigation} instanceId={instanceId} onForbidden={onForbidden} onWriting={onWriting} />
}

function RelationshipQuery({ api, model, navigation, instanceId, contextId, onForbidden, onWriting }: {
  api: ApiClient
  contextId?: string
  model: { link: DefinitionRecord; target: DefinitionRecord }
  navigation: SchemaLink
  instanceId: string
  onForbidden: (message: string) => void
  onWriting: (busy: boolean) => void
}) {
  const properties = model.target.definition.schema!.properties
  const primary = model.target.definition.schema!.storageBinding
  const filterProperties = primary ? properties.filter((property) => property.mapping?.dataSourceId === primary.dataSourceId && (!property.mapping.table || property.mapping.table === primary.table) && (!property.mapping.namespace || property.mapping.namespace === primary.namespace)) : properties
  const managed = model.link.definition.link!.storageBinding!.mode === 'managed'
  const temporal = !!model.link.definition.link!.temporal
  const [asOf, setAsOf] = useState<string>()
  const [select, setSelect] = useState<string[]>([])
  const [filterField, setFilterField] = useState('')
  const [op, setOp] = useState('eq')
  const [raw, setRaw] = useState('')
  const [limit, setLimit] = useState('25')
  const [executed, setExecuted] = useState<{ spec: QuerySpec; result: QueryResult; page: number }>()
  const [stale, setStale] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const [managing, setManaging] = useState(false)
  const [mutationBusy, setMutationBusy] = useState(false)
  const request = useRef<AbortController | undefined>(undefined)
  const property = filterProperties.find((item) => item.id === filterField)
  useEffect(() => () => request.current?.abort(), [])
  function change() {
    request.current?.abort(); setBusy(false); setStale(!!executed); setError(''); setNotice('')
  }
  async function run(cursor?: string) {
    let spec: QuerySpec
    try {
      if (cursor && executed) spec = { ...executed.spec, page: { ...executed.spec.page, cursor } }
      else {
        const editor: QueryEditor = { select, limit, sort: '', direction: 'asc', filter: { ...newGroup(), children: filterField ? [{ ...newCondition(filterProperties), field: filterField, op, raw }] : [] } }
        spec = { ...compileQuery(navigation.targetSchemaId, properties, editor), ...(asOf !== undefined ? { asOf: temporalTime(asOf) } : {}), via: { linkId: navigation.linkRef.id, direction: navigation.direction, instanceId, ...(contextId ? { contextId } : {}) } }
      }
    } catch (cause) { setError(errorMessage(cause)); return }
    request.current?.abort()
    const controller = new AbortController(); request.current = controller
    setBusy(true); setError(''); setNotice('')
    try {
      const result = await api.query(spec, controller.signal)
      if (!controller.signal.aborted) {
        setExecuted({ spec: { ...spec, page: { limit: spec.page.limit } }, result, page: cursor ? (executed?.page ?? 1) + 1 : 1 }); setStale(false)
      }
    } catch (cause) {
      if (!controller.signal.aborted) {
        setError(errorMessage(cause))
        if (cause instanceof ApiError && [401, 403].includes(cause.status)) { setExecuted(undefined); onForbidden(cause.status === 403 ? permissionMessage(cause.message) : cause.message) }
        if (cause instanceof ApiError && cause.code === 'invalid_cursor') setStale(true)
      }
    } finally { if (!controller.signal.aborted) setBusy(false) }
  }
  function changed(message: string) { change(); setNotice(`${message}。请重新查询关联数据。`) }
  function writingChanged(value: boolean) {
    setMutationBusy(value); onWriting(value)
    if (value) { request.current?.abort(); setBusy(false); setStale(!!executed) }
  }
  const result = executed?.result
  return <>
    <div className="query-related-heading"><strong>{navigation.name}</strong><ArrowRight size={15} /><span>{model.target.definition.name}</span><span className="badge">{navigation.direction === 'out' ? '正向' : '反向'} · {navigation.cardinality}</span></div>
    {model.link.definition.link?.composition && <p className="muted">{navigation.direction === 'out' ? '当前对象是整体。' : '当前对象是部件。'}{model.link.definition.link.requiredOwner
      ? '每个部件必须恰有一个整体。不能单独移除归属，请在同一事务内转移到其他整体或删除部件。'
      : '每个部件最多归属一个整体。若其他组合关系要求强制归属，也不能单独移除归属。'}</p>}
    {!managed && <p className="muted">已有数据库映射 · 只读关系</p>}
    {temporal && <QueryTime value={asOf} disabled={mutationBusy} onChange={value => { change(); setAsOf(value) }} />}
    <fieldset disabled={mutationBusy} className="query-related-fields"><legend>返回字段</legend>{properties.map((field) => <label key={field.id}><input type="checkbox" aria-label={`关联字段：${field.name}`} checked={select.includes(field.id)} onChange={(event) => { change(); setSelect(event.target.checked ? [...select, field.id] : select.filter((id) => id !== field.id)) }} />{field.name}</label>)}</fieldset>
    <fieldset disabled={mutationBusy} className="query-related-filter"><label className="field">筛选关联对象<select aria-label="关联筛选属性" value={filterField} onChange={(event) => { change(); setFilterField(event.target.value); setOp('eq'); setRaw('') }}><option value="">不附加筛选</option>{filterProperties.map((field) => <option key={field.id} value={field.id}>{field.name}</option>)}</select></label>
      {property && <><label className="field">条件<select aria-label="关联筛选条件" value={op} onChange={(event) => { change(); setOp(event.target.value) }}>{availableOperators(property).map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}</select></label>{!['isNull', 'isNotNull'].includes(op) && <label className="field" htmlFor="related-value">比较值{['in', 'notIn'].includes(op) ? <textarea id="related-value" value={raw} onChange={(event) => { change(); setRaw(event.target.value) }} placeholder="每行一个值" /> : <ValueInput id="related-value" property={property} value={raw} onChange={(value) => { change(); setRaw(value) }} />}</label>}</>}
      <label className="field">每页条数<input aria-label="关联每页条数" type="number" min="1" max="100" value={limit} onChange={(event) => { change(); setLimit(event.target.value) }} /></label>
    </fieldset>
    <div className="query-related-toolbar"><button type="button" className="button primary" disabled={busy || mutationBusy || !select.length} onClick={() => void run()}>{busy ? <LoaderCircle size={15} className="query-spin" /> : <Link2 size={15} />}查询关联对象</button>{busy && <button type="button" className="button" onClick={() => { request.current?.abort(); setBusy(false); setNotice('关联查询已取消。') }}>取消关联查询</button>}{managed && <button type="button" className="button" aria-expanded={managing} disabled={mutationBusy} onClick={() => setManaging(!managing)}>{managing ? '收起关系维护' : '维护对象关系'}</button>}</div>
    {error && <div className="notice notice-error" role="alert">{error}</div>}
    {notice && <div className="notice" role="status">{notice}</div>}
    {stale && result && <div className="notice" role="status">关联查询配置或数据已改变，请重新查询；续页已停用。</div>}
    {result?.asOf && <p className="muted">关系有效时点：{result.asOf}（续页沿用此时点）</p>}
    {result && <section aria-label="关联查询结果" className="query-related-results"><div className="table-wrap"><table><thead><tr><th>实例 ID</th>{result.fields.map((field) => <th key={field.id}>{field.name}</th>)}</tr></thead><tbody>{result.data.map((instance) => <tr key={instance.id}><td><code>{instance.id}</code></td>{result.fields.map((field) => <td key={field.id}>{propertyValueText(field, instance.values[field.id])}</td>)}</tr>)}</tbody></table></div>{!result.data.length && <p className="muted">没有匹配的关联对象。</p>}<div className="query-related-toolbar"><span className="muted">第 {executed!.page} 页 · 本页 {result.data.length} 条</span><button type="button" className="button" disabled={busy || stale || !result.hasMore || !result.nextCursor} onClick={() => void run(result.nextCursor)}>关联下一页<ArrowRight size={14} /></button></div></section>}
    {managed && managing && <ManagedRelations requiredOwner={!!model.link.definition.link?.requiredOwner} temporal={temporal} ordered={!!model.link.definition.link?.ordered && navigation.direction === 'out'} key={JSON.stringify([instanceId, contextId])} properties={model.link.definition.link?.properties ?? []} contextId={contextId} api={api} navigation={navigation} instanceId={instanceId} target={model.target} fields={select} onChanged={changed} onForbidden={onForbidden} onWriting={writingChanged} />}
  </>
}

function EdgeFields({ properties, values, editable, onChange }: {
  properties: LinkProperty[]; values: LinkValues; editable?: string[]; onChange: (next: LinkValues) => void
}) {
  const prefix = useId()
  function set(property: LinkProperty, value: string) {
    const next = { ...values }
    if (value === '') delete next[property.id]
    else next[property.id] = property.dataType === 'boolean' ? value === 'true' : value
    onChange(next)
  }
  return <div className="edge-fields">{properties.map(property =>
    <label className="field" key={property.id}>{property.name}
      <ValueInput disabled={editable !== undefined && !editable.includes(property.id)} property={property} id={`${prefix}-${property.id}`} value={String(values[property.id] ?? '')}
        onChange={value => set(property, value)} />
    </label>)}</div>
}

function ManagedRelations({ requiredOwner, temporal, ordered, properties, api, navigation, instanceId, contextId, target, fields, onChanged, onForbidden, onWriting }: {
  contextId?: string
  properties: LinkProperty[]
  requiredOwner: boolean
  ordered: boolean
  temporal: boolean
  api: ApiClient; navigation: SchemaLink; instanceId: string; target: DefinitionRecord; fields: string[]
  onChanged: (message: string) => void; onForbidden: (message: string) => void; onWriting: (busy: boolean) => void
}) {
  const [editing, setEditing] = useState<LinkInstance>()
  const [draft, setDraft] = useState<LinkValues>({})
  const [access, setAccess] = useState<LinkWriteCapabilities>()
  const [edges, setEdges] = useState<LinkInstancePage & Partial<Pick<LinkOrderPage, 'etag' | 'complete'>>>()
  const [beforeId, setBeforeId] = useState('')
  const [orderDirection, setOrderDirection] = useState<'asc' | 'desc'>('asc')
  const [candidates, setCandidates] = useState<QueryResult>()
  const [candidateSpec, setCandidateSpec] = useState<QuerySpec>()
  const [selected, setSelected] = useState('')
  const [loading, setLoading] = useState(false)
  const [writing, setWriting] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const [confirmRemove, setConfirmRemove] = useState<LinkInstance>()
  const [validFrom, setValidFrom] = useState('')
  const [validTo, setValidTo] = useState('')
  const [validityEdit, setValidityEdit] = useState<LinkInstance>()
  const [intervalMode, setIntervalMode] = useState<'current' | 'asOf' | 'all'>('current')
  const [intervalTime, setIntervalTime] = useState('')
  const alive = useRef(true)
  const request = useRef<AbortController | undefined>(undefined)
  useEffect(() => { alive.current = true; return () => { alive.current = false; request.current?.abort() } }, [])
  useEffect(() => {
    const controller = new AbortController()
    api.linkWriteCapabilities(navigation.linkRef.id, controller.signal).then(value => {
      if (!controller.signal.aborted) setAccess(value)
    }).catch(cause => { if (!controller.signal.aborted) report(cause) })
    return () => controller.abort()
  }, [api, navigation.linkRef.id])
  const readable = properties.filter(field => (edges?.readableFields ?? access?.readableFields ?? []).includes(field.id))
  const writable = properties.filter(field => access?.writableFields.includes(field.id))
  const editable = readable.filter(field => access?.editableFields.includes(field.id)).map(field => field.id)
  function report(cause: unknown) {
    setError(errorMessage(cause))
    if (cause instanceof ApiError && [401, 403].includes(cause.status)) { setAccess(undefined); setEdges(undefined); setCandidates(undefined); setEditing(undefined); setValidityEdit(undefined); setDraft({}); onForbidden(cause.status === 403 ? permissionMessage(cause.message) : cause.message) }
  }
  async function readEdges(cursor?: string, direction = orderDirection) {
    request.current?.abort()
    const controller = new AbortController(); request.current = controller
    setLoading(true); setError(''); setConfirmRemove(undefined); setEditing(undefined); setValidityEdit(undefined)
    try {
      const time = temporal ? intervalMode === 'all' ? { allIntervals: true } : intervalMode === 'asOf' ? { asOf: temporalTime(intervalTime) } : {} : undefined
      const result = ordered ? await api.linkOrder(navigation.linkRef.id, instanceId, cursor, controller.signal, direction) : temporal
        ? await api.listLinkInstances(navigation.linkRef.id, navigation.direction, instanceId, cursor, controller.signal, contextId, time)
        : await api.listLinkInstances(navigation.linkRef.id, navigation.direction, instanceId, cursor, controller.signal, ...(contextId ? [contextId] : []))
      if (!controller.signal.aborted) { setEdges(result); setBeforeId('') }
    } catch (cause) { if (!controller.signal.aborted) report(cause) }
    finally { if (!controller.signal.aborted) setLoading(false) }
  }
  async function readCandidates(cursor?: string) {
    if (!fields.length) { setError('请先选择关联对象的返回字段，再读取可关联对象。'); return }
    request.current?.abort()
    const controller = new AbortController(); request.current = controller
    setLoading(true); setError(''); setSelected(''); setDraft({})
    const spec: QuerySpec = cursor && candidateSpec ? { ...candidateSpec, page: { ...candidateSpec.page, cursor } } : { from: { schemaId: target.definition.id }, select: fields, page: { limit: 25 } }
    try {
      const result = await api.query(spec, controller.signal)
      if (!controller.signal.aborted) { setCandidates(result); setCandidateSpec({ ...spec, page: { limit: spec.page.limit } }) }
    } catch (cause) { if (!controller.signal.aborted) report(cause) }
    finally { if (!controller.signal.aborted) setLoading(false) }
  }
  async function write(edge?: LinkInstance, replace = false) {
    if (writing || !access || !edge && !selected || edge && !replace && requiredOwner) return
    setWriting(true); onWriting(true); setError(''); setNotice('')
    try {
      if (edge && replace) {
        const updated = await api.replaceLinkValues(edge, edge.values ?? {}, contextId)
        if (!alive.current) return
        setEdges(page => !ordered && page ? { ...page, data: page.data.map(item => item.id === edge.id ? updated : item) } : undefined)
        setEditing(undefined)
        setNotice('关系属性已保存')
        onChanged('关系属性已保存')
        return
      }
      if (edge) await api.deleteLinkInstance(navigation.linkRef.id, edge.id, edge.etag, ...(contextId ? [contextId] : []))
      else {
        const sourceId = navigation.direction === 'out' ? instanceId : selected
        const targetId = navigation.direction === 'out' ? selected : instanceId
        if (ordered) {
          if (!edges?.etag || !edges.complete) throw new Error('请先读取完整可见的成员顺序。')
          await api.changeLinkOrder(navigation.linkRef.id, edges.etag, { sourceId, targetId, beforeId: beforeId || undefined, ...(Object.keys(draft).length ? { values: draft } : {}) })
        }
        else if (temporal) await api.createLinkInstance(navigation.linkRef.id, sourceId, targetId, contextId, draft, linkValidity(validFrom, validTo))
        else if (properties.length) await api.createLinkInstance(navigation.linkRef.id, sourceId, targetId, contextId, draft)
        else await api.createLinkInstance(navigation.linkRef.id, sourceId, targetId, ...(contextId ? [contextId] : []))
      }
      if (!alive.current) return
      setConfirmRemove(undefined); setEditing(undefined); setDraft({}); setSelected(''); setEdges(undefined); setValidFrom(''); setValidTo('')
      const message = edge ? '关系已移除' : '关系已添加'
      setNotice(message); onChanged(message)
    } catch (cause) {
      if (!alive.current) return
      report(cause)
      if (cause instanceof ApiError && cause.status === 412) { setConfirmRemove(undefined); setEditing(undefined); setEdges(undefined); setNotice('关系已改变，请重新读取已有关系后再操作。') }
      else if (!(cause instanceof ApiError) || cause.status === 0 || cause.status >= 500) setNotice('请求结果未确认，请重新读取已有关系核对结果后再操作。')
    } finally { if (alive.current) setWriting(false); onWriting(false) }
  }
  async function move(edge: LinkOrderItem, direction: 'up' | 'down') {
    if (!edges?.etag || !edges.complete || writing) return
    setWriting(true); onWriting(true); setError(''); setNotice('')
    try {
      await api.changeLinkOrder(navigation.linkRef.id, edges.etag, { sourceId: instanceId, edgeId: edge.id,
        ...(direction === 'up' ? { beforeId: edge.previousEdgeId } : { afterId: edge.nextEdgeId }) })
      if (!alive.current) return
      await readEdges()
      setNotice('成员顺序已保存'); onChanged('成员顺序已保存')
    } catch (cause) {
      if (!alive.current) return
      report(cause)
      setEdges(undefined)
      setNotice('请重新读取成员顺序，核对结果后再操作。')
    } finally { if (alive.current) setWriting(false); onWriting(false) }
  }
  async function saveValidity() {
    if (!validityEdit || writing || !access?.canQuery || !access.canCreate || !access.canDelete) return
    let input
    try { input = linkValidity(validityEdit.validFrom ?? '', validityEdit.validTo ?? '') }
    catch (cause) { setError(errorMessage(cause)); return }
    setWriting(true); onWriting(true); setError(''); setNotice('')
    try {
      await api.updateLinkValidity(validityEdit, input)
      if (!alive.current) return
      setValidityEdit(undefined); setEdges(undefined)
      setNotice('有效期已保存，请重新读取已有关系。'); onChanged('关系有效期已保存')
    } catch (cause) {
      if (!alive.current) return
      report(cause)
      if (!(cause instanceof ApiError) || cause.status === 0 || cause.status >= 500 || cause.status === 412) {
        setValidityEdit(undefined); setEdges(undefined)
        setNotice('请重新读取已有关系核对有效期，再继续操作。')
      }
    } finally { if (alive.current) setWriting(false); onWriting(false) }
  }
  function candidateLabel(instance: Instance) {
    const values = (candidates?.fields ?? []).slice(0, 3).map((field) => propertyValueText(field, instance.values[field.id])).filter(Boolean).join(' · ')
    return `${values || target.definition.name}（${instance.id}）`
  }
  return <section className="query-related-manage" aria-label="维护对象关系">
    <h3>维护对象关系</h3><p className="muted">{requiredOwner ? '强制归属生效，不能单独移除关系。' : '添加或移除关联，不会删除两端对象。'}只显示当前有权访问的实例。</p>
    {error && <div className="notice notice-error" role="alert">{error}</div>}{notice && <div className="notice" role="status"><Check size={15} />{notice}</div>}
    <fieldset disabled={writing || loading || !access} className="query-related-manage-fields"><div className="query-related-toolbar"><button type="button" className="button" disabled={!access?.canCreate} onClick={() => void readCandidates()}><RefreshCw size={14} />读取可关联对象</button>{candidates?.hasMore && <button type="button" className="button" disabled={!candidates.nextCursor} onClick={() => void readCandidates(candidates.nextCursor)}>更多可关联对象</button>}</div>
      {candidates && <div className="query-related-add"><label className="field">选择{target.definition.name}<select aria-label="选择要关联的对象" value={selected} onChange={(event) => { setSelected(event.target.value); setDraft({}) }}><option value="">{candidates.data.length ? '选择对象' : '本页没有可关联对象'}</option>{candidates.data.map((instance) => <option key={instance.id} value={instance.id}>{candidateLabel(instance)}</option>)}</select></label>
        {ordered && <label className="field">插入位置<select value={beforeId} onChange={event => setBeforeId(event.target.value)} disabled={!edges?.complete}>
          <option value="">末尾</option>{edges?.data.map(edge => <option key={edge.id} value={edge.id}>在 {edge.targetId} 前</option>)}
        </select></label>}
        {selected && writable.length > 0 && <EdgeFields properties={writable} values={draft} onChange={setDraft} />}
        {selected && temporal && <TemporalFields from={validFrom} to={validTo} onChange={(from, to) => { setValidFrom(from); setValidTo(to) }} />}
        <button type="button" className="button primary" disabled={!selected || !access?.canCreate || ordered && (!edges?.complete || !access?.canDelete)} onClick={() => void write()}><Plus size={14} />添加关系</button></div>}
      {temporal && <div className="temporal-query">
        <label className="field">关系事实范围<select value={intervalMode} onChange={event => { request.current?.abort(); setLoading(false); setIntervalMode(event.target.value as typeof intervalMode); setEdges(undefined); setValidityEdit(undefined); setConfirmRemove(undefined) }}>
          <option value="current">当前有效</option><option value="asOf">指定时点有效</option><option value="all">全部有效区间</option>
        </select></label>
        {intervalMode === 'asOf' && <label className="field">事实查询时点<input value={intervalTime} onChange={event => { request.current?.abort(); setLoading(false); setIntervalTime(event.target.value); setEdges(undefined); setValidityEdit(undefined) }} placeholder="2026-12-01T00:00:00+08:00" spellCheck={false} /></label>}
        <p className="muted">全部区间包含过去和未来的关系事实。删除事实会同时移除其历史区间；终止关系请修改失效时间。</p>
      </div>}
      <div className="query-related-toolbar"><button type="button" className="button" disabled={!access?.canQuery} onClick={() => void readEdges()}><RefreshCw size={14} />读取已有关系</button>{edges?.hasMore && <button type="button" className="button" disabled={!edges.nextCursor} onClick={() => void readEdges(edges.nextCursor)}>更多已有关系</button>}</div>
      {temporal && edges?.asOf && <p className="muted">关系有效时点：{edges.asOf}（续页沿用此时点）</p>}
      {ordered && <div className="query-related-toolbar">
        <label className="field">成员显示顺序<select value={orderDirection} onChange={event => { const direction = event.target.value as 'asc' | 'desc'; setOrderDirection(direction); void readEdges(undefined, direction) }}>
          <option value="asc">从前到后</option><option value="desc">从后到前</option>
        </select></label>
        <p className="muted">先读取已有关系再调整。新增成员可插入本页成员之前或整个范围的末尾。</p>
      </div>}
      {ordered && edges && !edges.complete && <p className="notice">当前成员不完全可见，顺序调整已停用；可见项不跨过隐藏成员认定前后邻居。</p>}
      {edges && <div className="table-wrap"><table aria-label="已有关系"><thead><tr><th>关联对象 ID</th>{temporal && <th>有效区间</th>}{readable.length > 0 && <th>关系属性</th>}<th>操作</th></tr></thead><tbody>{edges.data.map((edge) => <tr key={edge.id}><td><code>{navigation.direction === 'out' ? edge.targetId : edge.sourceId}</code></td>
        {temporal && <td className="temporal-edge-time"><div>生效：{edge.validFrom}</div><div>失效：{edge.validTo || '持续有效'}</div></td>}
        {readable.length > 0 && <td>{readable.map(property => {
          const value = edge.values?.[property.id]
          return <div key={property.id}>{property.name} · {typeof value === 'boolean' ? value ? '是' : '否' : value ?? '—'}</div>
        })}</td>}
        <td>{ordered && <span className="query-related-toolbar">
          <button type="button" className="button subtle" disabled={!edges.complete || !access?.canCreate || !access?.canDelete || !(edge as LinkOrderItem).previousEdgeId} onClick={() => void move(edge as LinkOrderItem, 'up')}>上移</button>
          <button type="button" className="button subtle" disabled={!edges.complete || !access?.canCreate || !access?.canDelete || !(edge as LinkOrderItem).nextEdgeId} onClick={() => void move(edge as LinkOrderItem, 'down')}>下移</button>
        </span>}
        {editable.length > 0 && <button type="button" className="button" onClick={() => { setNotice(''); setConfirmRemove(undefined); setValidityEdit(undefined); setEditing(edge) }}>编辑属性</button>}
        {temporal && <button type="button" className="button" disabled={!access?.canQuery || !access.canCreate || !access.canDelete} onClick={() => { setError(''); setNotice(''); setEditing(undefined); setConfirmRemove(undefined); setValidityEdit(edge) }}>编辑有效期</button>}
        <button type="button" className="button subtle" disabled={requiredOwner || !access?.canDelete} onClick={() => { setEditing(undefined); setValidityEdit(undefined); setConfirmRemove(edge) }}><Trash2 size={14} />{temporal ? '删除事实' : '移除关系'}</button></td></tr>)}</tbody></table>{!edges.data.length && <p className="muted">暂无可见关系。</p>}</div>}
      {validityEdit && <section className="edge-editor" aria-label="编辑关系有效期"><h3>编辑关系有效期</h3>
        <p className="muted">关联对象 {navigation.direction === 'out' ? validityEdit.targetId : validityEdit.sourceId}。更正时间区间会重新检查重叠及基数约束。</p>
        <TemporalFields from={validityEdit.validFrom ?? ''} to={validityEdit.validTo ?? ''} onChange={(validFrom, validTo) => setValidityEdit({ ...validityEdit, validFrom, validTo })} />
        <div className="query-related-toolbar"><button type="button" className="button primary" onClick={() => void saveValidity()}>保存有效期</button><button type="button" className="button" onClick={() => setValidityEdit(undefined)}>取消</button></div>
      </section>}
      {editing && <section className="edge-editor" aria-label="编辑关系属性">
        <h3>编辑关系属性</h3>
        <p className="muted">关联对象 <code>{navigation.direction === 'out' ? editing.targetId : editing.sourceId}</code> · 保存时清除留空的属性。</p>
        <EdgeFields properties={readable} editable={editable} values={editing.values ?? {}} onChange={values => setEditing({ ...editing, values })} />
        <div className="query-related-toolbar">
          <button type="button" className="button primary" onClick={() => void write(editing, true)}>保存属性</button>
          <button type="button" className="button" onClick={() => setEditing(undefined)}>取消</button>
          <button type="button" className="button subtle" onClick={() => setEditing({ ...editing, values: Object.fromEntries(Object.entries(editing.values ?? {}).filter(([id]) => !editable.includes(id))) })}>清空属性</button>
        </div>
      </section>}
      {confirmRemove && <div className="notice" role="alert"><p>{temporal ? '确认删除此关系事实及其有效区间？若只是终止关系，请取消后编辑失效时间。' : `确认移除与对象 ${navigation.direction === 'out' ? confirmRemove.targetId : confirmRemove.sourceId} 的关系？`}</p><div className="query-related-toolbar"><button type="button" className="button" onClick={() => void write(confirmRemove)}>{temporal ? '确认删除事实' : '确认移除关系'}</button><button type="button" className="button subtle" onClick={() => setConfirmRemove(undefined)}>保留关系</button></div></div>}
    </fieldset>{(loading || writing) && <p className="muted"><LoaderCircle size={14} className="query-spin" />{writing ? '正在保存关系…' : '正在读取…'}</p>}
  </section>
}
