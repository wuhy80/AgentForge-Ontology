import { useState } from 'react'
import { Dialog } from '../../components/Dialog'
import { ApiError, type ApiClient } from '../../lib/api'
import type { DefinitionRecord } from '../../lib/types'

export function DiscardDraftButton({ api, record, disabled, onBusy, onDiscarded, onError }: {
  api: ApiClient; record: DefinitionRecord; disabled: boolean
  onBusy: (busy: boolean) => void; onDiscarded: () => Promise<void>; onError: (cause: unknown) => void
}) {
  const [confirmETag, setConfirmETag] = useState<string>()
  const [sending, setSending] = useState(false)
  async function discard() {
    if (disabled || sending || confirmETag !== record.etag) return
    setSending(true); onBusy(true)
    try {
      try {
        await api.discardDraft(record.definition.id, record.etag)
      } catch (cause) {
        // A previous request may have removed the draft before its response was lost.
        if (!(cause instanceof ApiError) || cause.status !== 404) throw cause
      }
      setConfirmETag(undefined)
      await onDiscarded()
    } catch (cause) {
      setConfirmETag(undefined); onError(cause)
    } finally {
      setSending(false); onBusy(false)
    }
  }
  return <>
    <button type="button" className="button subtle" disabled={disabled} onClick={() => setConfirmETag(record.etag)}>放弃修改草稿</button>
    {confirmETag === record.etag && <Dialog title="放弃修改草稿" description={record.definition.name} onClose={() => setConfirmETag(undefined)} closeDisabled={sending}>
      <p>这份草稿中的修改将被删除。当前生效定义会继续使用。</p>
      <div className="dialog-actions">
        <button type="button" className="button" disabled={sending} onClick={() => setConfirmETag(undefined)}>取消</button>
        <button type="button" className="button danger" disabled={disabled || sending} onClick={() => void discard()}>确认放弃</button>
      </div>
    </Dialog>}
  </>
}
