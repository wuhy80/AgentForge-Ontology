import { useState } from 'react'
import { ApiError, type ApiClient } from '../../lib/api'
import type { DefinitionRecord } from '../../lib/types'

type Options = {
  api: ApiClient
  record?: DefinitionRecord
  available: boolean
  disabled: boolean
  kindLabel?: string
  onBusy: (busy: boolean) => void
  onError: (cause: unknown) => void
  onDeleted?: () => void
}

export function useDefinitionDeletion({ api, record, available, disabled, kindLabel, onBusy, onError, onDeleted }: Options) {
  const [confirmation, setConfirmation] = useState<{
    id: string; etag: string; tenant: string; status: DefinitionRecord['status']; retry: boolean
  }>()
  const [sending, setSending] = useState(false)
  const pending = record && confirmation && confirmation.id === record.definition.id && confirmation.etag === record.etag &&
    confirmation.tenant === record.definition.tenantId && confirmation.status === record.status ? confirmation : undefined
  const clear = () => setConfirmation(undefined)

  async function run(confirm: boolean) {
    if (!record || !available || disabled || sending) return
    const target = confirm ? pending : { id: record.definition.id, etag: record.etag, tenant: record.definition.tenantId, status: record.status, retry: false }
    if (!target) return
    setSending(true)
    onBusy(true)
    try {
      if (!confirm) {
        await api.previewDraftDeletion(target.id, target.etag)
        setConfirmation(target)
        return
      }
      await api.deleteUnpublishedDraft(target.id, target.etag)
    } catch (cause) {
      const uncertain = cause instanceof ApiError && (cause.code === 'network_error' || cause.status === 408 || cause.status >= 500)
      setConfirmation(confirm && uncertain ? { ...target, retry: true } : undefined)
      onError(cause)
      return
    } finally {
      setSending(false)
      onBusy(false)
    }
    clear()
    onDeleted?.()
  }

  const button = available && !pending && <button type="button" className="button subtle" disabled={disabled} onClick={() => void run(false)}>删除{kindLabel ?? '草稿'}</button>
  const notice = available && pending && <div key={pending.retry ? 'retry' : 'confirm'} className="notice notice-error" role="status">
    <p>{pending.retry ? '删除结果待确认。重试将使用同一定义和原凭证，服务会重新核对删除结果。'
      : kindLabel ? `确认删除此已停用的${kindLabel}？删除后无法恢复。` : '确认删除这份未发布的草稿？删除后无法恢复。'}</p>
    <div className="model-inline-actions">
      <button type="button" className="button subtle" autoFocus disabled={sending} onClick={clear}>{pending.retry ? '关闭' : '取消'}</button>
      <button type="button" className="button primary" disabled={disabled} onClick={() => void run(true)}>{pending.retry ? '重试原删除请求' : '确认删除'}</button>
    </div>
  </div>
  return { button, notice, clear }
}
