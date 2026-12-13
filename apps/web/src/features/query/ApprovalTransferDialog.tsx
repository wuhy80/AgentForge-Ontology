import { useEffect, useRef, useState } from 'react'
import { Dialog } from '../../components/Dialog'
import type { ApiClient } from '../../lib/api'
import { errorMessage } from './query'

export function ApprovalTransferDialog({ api, schemaId, recordId, approval, edit, onClose, onTransferred }: {
  api: ApiClient; schemaId: string; recordId: string; approval: { id: string; etag?: string }; edit: boolean; onClose: () => void; onTransferred: () => void
}) {
  const [assignee, setAssignee] = useState(''), [note, setNote] = useState('')
  const [busy, setBusy] = useState(false), [error, setError] = useState('')
  const [history, setHistory] = useState<Awaited<ReturnType<ApiClient['approvalTransfers']>>>()
  const action = useRef<AbortController | undefined>(undefined)
  const intent = useRef<{ hash: string; key: string } | undefined>(undefined)
  useEffect(() => {
    const controller = new AbortController()
    api.approvalTransfers(schemaId, recordId, approval.id, controller.signal).then(value => { if (!controller.signal.aborted) setHistory(value) }).catch(cause => { if (!controller.signal.aborted) setError(errorMessage(cause)) })
    return () => { controller.abort(); action.current?.abort() }
  }, [api, schemaId, recordId, approval.id])
  async function transfer() {
    if (busy || !approval.etag) return
    const hash = JSON.stringify([assignee.trim(), note.trim()])
    if (intent.current?.hash !== hash) intent.current = { hash, key: crypto.randomUUID() }
    const controller = new AbortController(); action.current = controller
    setBusy(true); setError('')
    try {
      await api.transferStageApproval(schemaId, recordId, approval.id, approval.etag, { assignee: assignee.trim(), note: note.trim(), idempotencyKey: intent.current.key }, controller.signal)
      if (!controller.signal.aborted) onTransferred()
    } catch (cause) { if (!controller.signal.aborted) setError(errorMessage(cause)) }
    finally { if (!controller.signal.aborted) setBusy(false) }
  }
  return <Dialog title={edit ? '转派审批' : '转派轨迹'} onClose={onClose} closeDisabled={busy}>
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    {edit && <form className="query-approval-transfer" onSubmit={event => { event.preventDefault(); void transfer() }}>
      <p className="muted">转给原角色或用户组内有记录读写权限的其他人。同一人不能承担本轮两个审批席位。</p>
      <label className="field">新办理人 UUID<input value={assignee} maxLength={36} disabled={busy} onChange={event => setAssignee(event.target.value)} /></label>
      <label className="field">转派说明<textarea value={note} maxLength={500} disabled={busy} onChange={event => setNote(event.target.value)} /></label>
      <div className="query-actions"><button className="button primary" disabled={busy || !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(assignee.trim()) || !note.trim()}>{busy ? '正在转派…' : '确认转派'}</button><button type="button" className="button" disabled={busy} onClick={onClose}>取消</button></div>
    </form>}
    <h3>转派轨迹</h3>
    {!history ? <p className="muted">正在读取…</p> : !history.data.length ? <p className="muted">暂无转派记录</p> : <ol>{history.data.map(item => <li key={item.id} style={{ overflowWrap: 'anywhere' }}><p><time>{item.at}</time></p><p>{item.fromAssignee} → {item.toAssignee}</p><p>{item.note}</p></li>)}</ol>}
    {history?.hasMore && <p className="muted">仅展示最近50次转派。</p>}
  </Dialog>
}
