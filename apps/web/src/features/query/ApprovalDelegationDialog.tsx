import { useEffect, useRef, useState } from 'react'
import { Dialog } from '../../components/Dialog'
import type { ApiClient } from '../../lib/api'
import { errorMessage } from './query'

function tomorrow() {
  const value = new Date(Date.now() + 24 * 60 * 60 * 1000)
  return new Date(value.getTime() - value.getTimezoneOffset() * 60 * 1000).toISOString().slice(0, 16)
}

export function ApprovalDelegationDialog({ api, schemaId, recordId, approval, mode, onClose, onChanged }: {
  api: ApiClient; schemaId: string; recordId: string; approval: { id: string; etag?: string; delegateId?: string }; mode: 'grant' | 'revoke' | 'history'; onClose: () => void; onChanged: () => void
}) {
  const [delegate, setDelegate] = useState(''), [until, setUntil] = useState(tomorrow), [note, setNote] = useState('')
  const [busy, setBusy] = useState(false), [error, setError] = useState('')
  const [history, setHistory] = useState<Awaited<ReturnType<ApiClient['approvalDelegations']>>>()
  const active = useRef<AbortController | undefined>(undefined)
  const intent = useRef<{ hash: string; key: string } | undefined>(undefined)
  useEffect(() => {
    const controller = new AbortController()
    api.approvalDelegations(schemaId, recordId, approval.id, controller.signal).then(value => { if (!controller.signal.aborted) setHistory(value) }).catch(cause => { if (!controller.signal.aborted) setError(errorMessage(cause)) })
    return () => { controller.abort(); active.current?.abort() }
  }, [api, schemaId, recordId, approval.id])
  const expires = new Date(until).getTime()
  const valid = mode === 'revoke' || (/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(delegate.trim()) && Number.isFinite(expires) && expires > Date.now() && expires <= Date.now() + 30 * 24 * 60 * 60 * 1000)
  async function save() {
    if (busy || mode === 'history' || !approval.etag || !valid) return
    const body = { operation: mode, ...(mode === 'grant' ? { delegateId: delegate.trim(), expiresAt: new Date(until).toISOString() } : {}), note: note.trim() }
    const hash = JSON.stringify(body)
    if (intent.current?.hash !== hash) intent.current = { hash, key: crypto.randomUUID() }
    const controller = new AbortController(); active.current = controller
    setBusy(true); setError('')
    try {
      await api.changeApprovalDelegation(schemaId, recordId, approval.id, approval.etag, { ...body, idempotencyKey: intent.current.key }, controller.signal)
      if (!controller.signal.aborted) onChanged()
    } catch (cause) { if (!controller.signal.aborted) setError(errorMessage(cause)) }
    finally { if (!controller.signal.aborted) setBusy(false) }
  }
  return <Dialog title={mode === 'grant' ? '委托办理' : mode === 'revoke' ? '撤回委托' : '委托记录'} onClose={onClose} closeDisabled={busy}>
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    {mode !== 'history' && <form className="query-approval-transfer" onSubmit={event => { event.preventDefault(); void save() }}>
      {mode === 'grant' ? <>
        <p className="muted">委托同租户有记录读写权限的用户代为办理，原审批责任保留。到期后由原办理人继续处理，最长30天。</p>
        <label className="field">受托人 UUID<input value={delegate} maxLength={36} disabled={busy} onChange={event => setDelegate(event.target.value)} /></label>
        <label className="field">委托截止时间<input type="datetime-local" value={until} disabled={busy} onChange={event => setUntil(event.target.value)} /></label>
      </> : <p className="muted">撤回后，受托人不能再决定此待办，由原办理人继续处理。</p>}
      <label className="field">{mode === 'grant' ? '委托说明' : '撤回说明'}<textarea value={note} maxLength={500} disabled={busy} onChange={event => setNote(event.target.value)} /></label>
      <div className="query-actions"><button className="button primary" disabled={busy || !valid || !note.trim()}>{busy ? '正在保存…' : mode === 'grant' ? '确认委托' : '确认撤回'}</button><button type="button" className="button" disabled={busy} onClick={onClose}>取消</button></div>
    </form>}
    <h3>委托记录</h3>
    {!history ? <p className="muted">正在读取…</p> : !history.data.length ? <p className="muted">暂无委托记录</p> : <ol>{history.data.map(item => <li key={item.id} style={{ overflowWrap: 'anywhere' }}><p>{item.operation === 'grant' ? '委托办理' : '撤回委托'} · {new Date(item.at).toLocaleString('zh-CN')}</p><p>受托人 {item.delegateId}</p><p>原截止时间 {new Date(item.expiresAt).toLocaleString('zh-CN')}</p><p>{item.note}</p></li>)}</ol>}
    {history?.hasMore && <p className="muted">仅展示最近50次委托操作。</p>}
  </Dialog>
}
