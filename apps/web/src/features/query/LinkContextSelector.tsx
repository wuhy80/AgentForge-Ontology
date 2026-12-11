import { useEffect, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import type { ApiClient } from '../../lib/api'
import type { QueryResult } from '../../lib/types'
import { errorMessage, propertyValueText } from './query'

// Changing scope remounts the result and mutation controls together, invalidating
// any pending request, confirmation, or cursor associated with the previous row.
export function LinkContextSelector({ api, schemaId, disabled, children }: {
  api: ApiClient; schemaId?: string; disabled?: boolean; children: (id?: string) => ReactNode
}) {
  const [id, setId] = useState('')
  const [rows, setRows] = useState<QueryResult>()
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const request = useRef<AbortController | undefined>(undefined)
  useEffect(() => () => request.current?.abort(), [])
  async function list(cursor?: string) {
    if (!schemaId) return
    request.current?.abort()
    const controller = new AbortController()
    request.current = controller
    setBusy(true); setError('')
    try {
      const models = await api.queryContext({ schemaId, limit: 1 }, controller.signal)
      const fields = models.models.find(m => m.schemaId === schemaId)?.fields.filter(f => !f.calculated && !f.fileKind).slice(0, 2) ?? []
      if (!fields.length) throw new Error('没有可列出的上下文字段，可输入已知实例 ID。')
      const next = await api.query({ from: { schemaId }, select: fields.map(f => f.id), page: { limit: 25, cursor } }, controller.signal)
      if (!controller.signal.aborted) setRows(next)
    } catch (cause) { if (!controller.signal.aborted) { setRows(undefined); setId(''); setError(errorMessage(cause)) } }
    finally { if (!controller.signal.aborted) setBusy(false) }
  }
  if (!schemaId) return <>{children()}</>
  const valid = /^[\da-f]{8}(?:-[\da-f]{4}){3}-[\da-f]{12}$/i.test(id)
  return <>
    <fieldset className="form-grid" disabled={disabled || busy}>
      <legend>业务上下文</legend>
      <label>上下文实例 ID<input className="field" value={id} onChange={e => setId(e.target.value.trim())} /></label>
      <div className="query-actions"><button type="button" className="button" onClick={() => void list()}>读取可选上下文</button>
        {rows?.nextCursor && <button type="button" className="button" onClick={() => void list(rows.nextCursor)}>更多上下文</button>}</div>
      {rows && <label>选择上下文实例<select className="field" value={rows.data.some(row => row.id === id) ? id : ''} onChange={e => setId(e.target.value)}>
        <option value="">{rows.data.length ? '选择实例' : '没有可见实例'}</option>
        {rows.data.map(row => <option key={row.id} value={row.id}>{rows.fields.map(f => propertyValueText(f, row.values[f.id])).filter(Boolean).join(' · ')}（{row.id}）</option>)}
      </select></label>}
    </fieldset>
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    {valid && <div key={id}>{children(id)}</div>}
  </>
}
