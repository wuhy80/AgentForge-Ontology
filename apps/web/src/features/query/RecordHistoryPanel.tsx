import { useEffect, useRef, useState } from 'react'
import { History, LoaderCircle, RefreshCw, RotateCcw } from 'lucide-react'
import { ApiError, type ApiClient } from '../../lib/api'
import type { Instance, JsonValue, RecordHistoryDetail, RecordHistoryEntry, RecordHistoryFieldChange, RecordHistoryPage, RecordHistoryRestoreRequest } from '../../lib/types'
import { errorMessage, propertyValueText } from './query'

const operationLabels: Record<string, string> = { create: '创建', update: '修改', delete: '删除', restore: '恢复' }
type RestoreIntent = { revision: string; body: RecordHistoryRestoreRequest; condition: { etag: string } | { absent: true } }

export function RecordHistoryPanel({ api, schemaId, recordId, onRestored, onBusyChange }: {
  api: ApiClient; schemaId: string; recordId: string; onRestored: (instance: Instance) => void; onBusyChange?: (busy: boolean) => void
}) {
  const [open, setOpen] = useState(false)
  const [available, setAvailable] = useState<boolean>()
  const [restoreAvailable, setRestoreAvailable] = useState(false)
  const [page, setPage] = useState<RecordHistoryPage>()
  const [detail, setDetail] = useState<RecordHistoryDetail>()
  const [selected, setSelected] = useState<string>()
  const [fields, setFields] = useState<string[]>([])
  const [refresh, setRefresh] = useState(0)
  const [loading, setLoading] = useState(false)
  const [detailLoading, setDetailLoading] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [confirming, setConfirming] = useState(false)
  const [uncertain, setUncertain] = useState(false)
  const intent = useRef<RestoreIntent | undefined>(undefined)
  const active = useRef<AbortController | null>(null)
  useEffect(() => () => active.current?.abort(), [])

  useEffect(() => {
    if (!open) return
    const controller = new AbortController()
    setLoading(true); setPage(undefined); setDetail(undefined); setSelected(undefined)
    async function load() {
      try {
        const caps = await api.dataCapabilities(controller.signal)
        if (controller.signal.aborted) return
        setAvailable(caps.recordHistory === true); setRestoreAvailable(caps.recordHistoryRestore === true)
        if (!caps.recordHistory) return
        const next = await api.getRecordHistory(schemaId, recordId, undefined, controller.signal)
        if (!controller.signal.aborted) setPage(next)
      } catch (reason) {
        if (!controller.signal.aborted) setError(errorMessage(reason))
      } finally { if (!controller.signal.aborted) setLoading(false) }
    }
    void load()
    return () => controller.abort()
  }, [api, schemaId, recordId, open, refresh])

  useEffect(() => {
    if (!selected || !open) return
    const controller = new AbortController()
    setDetailLoading(true); setDetail(undefined); setError(''); setConfirming(false); setUncertain(false); intent.current = undefined
    api.getRecordHistoryDetail(schemaId, recordId, selected, controller.signal).then(next => {
      if (controller.signal.aborted) return
      setDetail(next)
      setFields(next.restoreChanges.filter(change => change.restorable).map(change => change.fieldId))
    }).catch(reason => { if (!controller.signal.aborted) setError(errorMessage(reason)) })
      .finally(() => { if (!controller.signal.aborted) setDetailLoading(false) })
    return () => controller.abort()
  }, [api, schemaId, recordId, selected, open])

  async function more() {
    if (!page?.nextCursor || loading) return
    setLoading(true); setError('')
    const controller = new AbortController(); active.current = controller
    try {
      const next = await api.getRecordHistory(schemaId, recordId, page.nextCursor, controller.signal)
      if (!controller.signal.aborted) setPage({ ...next, data: [...page.data, ...next.data.filter(entry => !page.data.some(old => old.id === entry.id))] })
    } catch (reason) { if (!controller.signal.aborted) setError(errorMessage(reason)) }
    finally { if (!controller.signal.aborted) setLoading(false); active.current = null }
  }

  async function restore() {
    if (!detail || busy || !fields.length || !restoreAvailable) return
    if (!intent.current) {
      if (!detail.deleted && !detail.currentEtag) { setError('记录缺少当前并发凭证，请重新读取历史。'); return }
      intent.current = { revision: detail.entry.id, body: { fieldIds: [...fields].sort(), idempotencyKey: crypto.randomUUID() },
        condition: detail.deleted ? { absent: true } : { etag: detail.currentEtag! } }
    }
    const savedIntent = intent.current
    setBusy(true); onBusyChange?.(true); setError('')
    const controller = new AbortController(); active.current = controller
    try {
      const result = await api.restoreRecordHistory(schemaId, recordId, savedIntent.revision, savedIntent.body, savedIntent.condition, controller.signal)
      if (controller.signal.aborted) return
      intent.current = undefined; setUncertain(false); setConfirming(false); setSelected(undefined); setRefresh(value => value + 1)
      onRestored(result.instance)
    } catch (reason) {
      if (controller.signal.aborted) return
      setError(errorMessage(reason))
      const unknown = !(reason instanceof ApiError) || reason.status === 0 || reason.status === 408 || reason.status >= 500
      setUncertain(unknown)
      if (!unknown) { intent.current = undefined; setConfirming(false); setDetail(undefined); setSelected(undefined); setRefresh(value => value + 1) }
    } finally { if (!controller.signal.aborted) setBusy(false); onBusyChange?.(false); active.current = null }
  }

  const entries = page?.data ?? []
  const chosen = detail?.restoreChanges.filter(change => fields.includes(change.fieldId)) ?? []
  function valueText(change: RecordHistoryFieldChange, key: 'before' | 'after') {
    if (!Object.hasOwn(change, key)) return '不存在'
    const value = change[key] as JsonValue
    const property = detail?.fields.find(field => field.id === change.fieldId)
    return property ? propertyValueText(property, value) : value === null ? 'NULL' : typeof value === 'string' ? value : JSON.stringify(value)
  }
  function changes(items: RecordHistoryFieldChange[], selectable = false) {
    return <div className="history-differences">{items.map(change => <div className="history-difference" key={change.fieldId}>
      <div className="history-field-title">{selectable ? <label className="query-check"><input type="checkbox" disabled={!change.restorable || busy || uncertain}
        checked={fields.includes(change.fieldId)} onChange={event => setFields(previous => event.target.checked ? [...previous, change.fieldId] : previous.filter(id => id !== change.fieldId))} />
        {detail?.fields.find(field => field.id === change.fieldId)?.name ?? change.fieldId}</label>
        : <strong>{detail?.fields.find(field => field.id === change.fieldId)?.name ?? change.fieldId}</strong>}
        {selectable && !change.restorable && <span className="muted">当前不可恢复</span>}
      </div>
      <div className="history-values"><HistoryValue label={selectable ? '当前值' : '变更前'} value={valueText(change, 'before')} />
        <HistoryValue label={selectable ? '恢复后' : '变更后'} value={valueText(change, 'after')} /></div>
    </div>)}</div>
  }
  return <section className="record-history" aria-label="变更历史">
    <div className="history-heading"><h3><History size={16} />变更历史</h3>
      <button type="button" className="button subtle" aria-expanded={open} disabled={busy || uncertain} onClick={() => { setError(''); setOpen(value => !value) }}>{open ? '收起历史' : '查看历史'}</button></div>
    {open && <div className="history-content">
      {error && <div role="alert" className="notice notice-error">{error}</div>}
      {loading && !page && <p role="status"><LoaderCircle className="query-spin" size={16} />正在读取历史…</p>}
      {available === false && <p className="muted">当前服务尚未提供记录变更历史。</p>}
      {page && <>
        <div className="history-heading"><p className="muted">{page.deleted ? '记录已删除。可按当前权限恢复普通属性，附件内容、关系及流程历史不随之恢复。' : '历史记录只显示当前有权读取的字段。恢复会产生新的变更记录。'}</p>
          <button type="button" className="button subtle" disabled={busy || uncertain || loading} onClick={() => { setError(''); setRefresh(value => value + 1) }}><RefreshCw size={14} />刷新历史</button></div>
        {!entries.length && <p className="muted">暂无可见变更。历史从启用后的写入开始记录。</p>}
        <ol className="history-entries">{entries.map((entry: RecordHistoryEntry) => <li key={entry.id}>
          <button type="button" className={`button history-entry ${selected === entry.id ? 'active' : ''}`} disabled={busy || uncertain} aria-pressed={selected === entry.id} onClick={() => setSelected(entry.id)}>
            <span><strong>{operationLabels[entry.operation] ?? entry.operation}</strong><time dateTime={entry.createdAt}>{new Date(entry.createdAt).toLocaleString('zh-CN')}</time></span>
            <span className="muted">操作人：{entry.actorId} · {entry.changedFieldIds.length} 个可见字段</span>
          </button></li>)}</ol>
        {page.hasMore && <button type="button" className="button subtle" disabled={loading || busy || uncertain} onClick={() => void more()}>{loading ? '正在读取…' : '读取更早记录'}</button>}
      </>}
      {detailLoading && <p role="status">正在读取字段差异…</p>}
      {detail && <div className="history-detail">
        <h4>本次变更</h4>{detail.changes.length ? changes(detail.changes) : <p className="muted">本次没有可见字段差异。</p>}
        {detail.entry.restoredFrom && <p className="muted">恢复来源：{detail.entry.restoredFrom}</p>}
        {restoreAvailable && detail.restoreChanges.length > 0 && <>
          <h4>{detail.deleted ? '重建记录预览' : '恢复预览'}</h4>
          <p className="muted">勾选要恢复的字段，并核对当前值与恢复后的值。{detail.deleted ? '未选字段使用当前模型的默认值或空值，必填字段仍需满足要求。' : '其他字段保留当前状态。'}</p>
          {changes(detail.restoreChanges, true)}
          {!confirming ? <button type="button" className="button" disabled={!fields.length || busy} onClick={() => setConfirming(true)}><RotateCcw size={15} />{detail.deleted ? '恢复已删除记录' : '恢复所选字段'}</button>
            : <div className="notice history-confirm">
              <p>{uncertain ? '恢复结果尚未确认。请重试原请求，系统会核对原有回执。' : `确认${detail.deleted ? '重建记录并' : ''}恢复这 ${chosen.length} 个字段？恢复后将按当前模型重新校验。`}</p>
              <div className="query-actions"><button type="button" className="button" disabled={busy || uncertain} onClick={() => setConfirming(false)}>取消恢复</button>
                <button type="button" className="button primary" disabled={busy} onClick={() => void restore()}>{busy ? '正在恢复…' : uncertain ? '重试原恢复' : '确认恢复'}</button></div>
            </div>}
        </>}
      </div>}
    </div>}
  </section>
}

function HistoryValue({ label, value }: { label: string; value: string }) {
  const [expanded, setExpanded] = useState(false)
  return <div><span className="muted">{label}</span><pre>{expanded || value.length <= 2000 ? value : value.slice(0, 2000) + '…'}</pre>
    {value.length > 2000 && <button type="button" className="button subtle" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>{expanded ? '收起内容' : '展开完整内容'}</button>}</div>
}
