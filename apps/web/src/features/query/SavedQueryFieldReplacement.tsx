import { useEffect, useRef, useState } from 'react'
import { Dialog } from '../../components/Dialog'
import type { ApiClient } from '../../lib/api'
import type { Expression, QueryContextField, QuerySpec, RowQueryNode, SavedQueryInput, SavedQuerySummary } from '../../lib/types'
import { errorMessage } from './query'

function referencedFields(query: QuerySpec) {
  const fields = new Set(query.select ?? [])
  function visit(expression?: Expression) {
    if (expression?.field) fields.add(expression.field)
    expression?.args?.forEach(visit)
  }
  visit(query.where)
  query.orderBy?.forEach(({ field }) => fields.add(field))
  query.aggregate?.groupBy?.forEach((field) => fields.add(field))
  query.aggregate?.measures.forEach(({ field }) => { if (field) fields.add(field) })
  return fields
}

export function SavedQueryFieldReplacement({ api, item, batch, onClose, onSaved }: {
  api: ApiClient
  item: SavedQuerySummary
  batch?: SavedQuerySummary[]
  onClose: () => void
  onSaved: () => void
}) {
  const [catalog, setCatalog] = useState<Record<string, QueryContextField[]>>({})
  const [roles, setRoles] = useState<RowQueryNode[]>([])
  const [role, setRole] = useState('')
  const [schemaId, setSchemaId] = useState('')
  const [used, setUsed] = useState(new Set<string>())
  const [from, setFrom] = useState('')
  const [to, setTo] = useState('')
  const [preview, setPreview] = useState<SavedQueryInput | true>()
  const [hasSQLSource, setHasSQLSource] = useState(false)
  const [busy, setBusy] = useState(true)
  const [error, setError] = useState('')
  const request = useRef<AbortController | null>(null)
  const selectedSchema = roles.find((node) => node.id === role)?.schemaId ?? schemaId
  const fields = catalog[selectedSchema] ?? []
  const reference = (id: string) => role ? `${role}.${id}` : id
  const source = fields.find((field) => field.id === from)
  const targets = source ? fields.filter((field) => field.id !== from && !field.deprecated &&
    field.dataType === source.dataType && field.nullable === source.nullable &&
    field.precision === source.precision && field.scale === source.scale &&
    field.enumId === source.enumId && field.fileKind === source.fileKind) : []

  useEffect(() => {
    const controller = new AbortController()
    request.current = controller
    async function load() {
      const saved = await api.getSavedQuery(item.id, controller.signal)
      if (saved.etag !== item.etag) throw new Error('查询模板已变化，请刷新目录。')
      const nodes = saved.query.rows?.nodes ?? []
      const id = saved.query.from.schemaId ?? ''
      const ids = [...new Set(nodes.length ? nodes.map((node) => node.schemaId) : [id])]
      const entries = await Promise.all(ids.map(async (schemaId) => {
        const context = await api.queryContext({ schemaId, limit: 1 }, controller.signal)
        return [schemaId, context.models.find((model) => model.schemaId === schemaId)?.fields ?? []] as const
      }))
      if (controller.signal.aborted) return
      const referenced = referencedFields(saved.query)
      const selectable = nodes.filter((node) => [...referenced].some((field) => field.startsWith(node.id + '.')))
      setCatalog(Object.fromEntries(entries))
      setSchemaId(id)
      setRoles(selectable)
      setRole(selectable[0]?.id ?? '')
      setUsed(referenced)
      setHasSQLSource(!!saved.source.text)
    }
    void load().catch((cause: unknown) => {
      if (!controller.signal.aborted) setError(errorMessage(cause))
    }).finally(() => { if (!controller.signal.aborted) setBusy(false) })
    return () => request.current?.abort()
  }, [api, item.id, item.etag])

  async function submit() {
    if (busy || !from || !to) return
    const controller = new AbortController()
    request.current = controller
    setBusy(true)
    setError('')
    try {
      if (batch) {
        await api.replaceSavedQueryBatch({
          schemaId: selectedSchema, fromFieldId: from, toFieldId: to,
          items: batch.map(({ id, etag }) => ({ id, etag, ...(role ? { nodeId: role } : {}) })),
        }, !preview, controller.signal)
        if (!controller.signal.aborted) {
          if (preview) onSaved()
          else setPreview(true)
        }
      } else if (!preview) {
        const checked = await api.previewSavedQueryReplacement(item.id, from, to, item.etag, controller.signal, role)
        if (!controller.signal.aborted) setPreview(checked)
      } else if (preview !== true) {
        await api.updateSavedQuery(item.id, preview, item.etag, controller.signal)
        if (!controller.signal.aborted) onSaved()
      }
    } catch (cause) {
      if (!controller.signal.aborted) setError(errorMessage(cause))
    } finally {
      if (!controller.signal.aborted) setBusy(false)
    }
  }

  return <Dialog title={batch ? '批量切换查询字段' : '切换查询字段'} onClose={onClose} closeDisabled={busy}>
    {batch && <><ul>{batch.map((selected) => <li key={selected.id}>{selected.name}</li>)}</ul>
      <p className="muted">所选模板须引用同一模型。关联行模板须在各模板使用相同角色标识。</p></>}
    <div className="form-grid">
      {!!roles.length && <label>关联角色<select className="field" value={role} disabled={busy} onChange={(event) => {
        setRole(event.target.value); setFrom(''); setTo(''); setPreview(undefined)
      }}>
        {roles.map((node) => <option key={node.id} value={node.id}>{node.alias}</option>)}
      </select></label>}
      <label>原字段<select className="field" value={from} disabled={busy} onChange={(event) => {
        setFrom(event.target.value); setTo(''); setPreview(undefined)
      }}>
        <option value="">选择已引用字段</option>
        {fields.filter((field) => used.has(reference(field.id))).map((field) => <option key={field.id} value={field.id}>{field.name}</option>)}
      </select></label>
      <label>目标字段<select className="field" value={to} disabled={busy || !from} onChange={(event) => {
        setTo(event.target.value); setPreview(undefined)
      }}>
        <option value="">选择目标字段</option>
        {targets.map((field) => <option key={field.id} value={field.id}>{field.name}</option>)}
      </select></label>
    </div>
    {preview && <p className="muted">{batch ? '所选模板' : '此模板'}中「{source?.name}」的引用将改为「{targets.find((field) => field.id === to)?.name}」。{(batch || hasSQLSource) && '确认后会清除原 SQL 编写文本。'}</p>}
    {error && <p className="notice notice-error" role="alert">{error}</p>}
    <div className="dialog-actions">
      <button type="button" className="button" disabled={busy} onClick={onClose}>取消</button>
      <button type="button" className="button primary" disabled={busy || !from || !to} onClick={() => void submit()}>
        {preview ? '确认切换' : '预览切换'}
      </button>
    </div>
  </Dialog>
}
