import { useEffect, useRef, useState } from 'react'
import { Dialog } from '../../components/Dialog'
import type { ApiClient } from '../../lib/api'

type Props = {
  api: ApiClient
  id: string
  etag: string
  status: 'active' | 'disabled'
  disabled: boolean
}

export function StorageRecoveryButton({ api, id, etag, status, disabled }: Props) {
  const [open, setOpen] = useState(false)
  const [phase, setPhase] = useState<'checking' | 'consistent' | 'mismatch' | 'recovering' | 'error'>('checking')
  const [error, setError] = useState('')
  const current = useRef<AbortController | null>(null)
  useEffect(() => () => current.current?.abort(), [])

  async function run(repair: boolean) {
    if (disabled || current.current || (repair && phase !== 'mismatch')) return
    const request = new AbortController()
    current.current = request
    setOpen(true)
    setError('')
    setPhase(repair ? 'recovering' : 'checking')
    try {
      if (repair) {
        const result = await api.recoverStorageState(id, status, etag, request.signal)
        if (result.definition.id !== id || result.etag !== etag || result.status !== status) throw new Error('定义状态已改变，请重新核对。')
        if (!request.signal.aborted) setPhase('consistent')
      } else {
        const result = await api.checkStorageState(id, status, etag, request.signal)
        if (result.definitionId !== id || result.targetStatus !== status || !['ready', 'lifecycle_paused'].includes(result.storageStatus)) {
          throw new Error('无法确认存储状态，请重新核对。')
        }
        const expected = status === 'active' ? 'ready' : 'lifecycle_paused'
        if (!request.signal.aborted) setPhase(result.storageStatus === expected ? 'consistent' : 'mismatch')
      }
    } catch (cause) {
      if (!request.signal.aborted) {
        setError(cause instanceof Error ? cause.message : '无法确认存储状态，请重新核对。')
        setPhase('error')
      }
    } finally {
      if (current.current === request) current.current = null
    }
  }

  function close() {
    current.current?.abort()
    current.current = null
    setOpen(false)
  }

  const active = status === 'active'
  return <>
    <button type="button" className="button subtle" disabled={disabled} onClick={() => void run(false)}>核对存储状态</button>
    {open && <Dialog title="核对存储状态" onClose={close} closeDisabled={phase === 'recovering'}>
      {phase === 'checking' && <p role="status">正在核对定义和存储状态…</p>}
      {phase === 'consistent' && <p role="status">{active ? '定义已生效，存储已就绪。' : '定义已停用，存储已暂停。'}</p>}
      {phase === 'mismatch' && <p>{active ? '定义已生效，但存储仍暂停。确认后将恢复存储访问。' : '定义已停用，但存储仍就绪。确认后将暂停存储访问。'}</p>}
      {phase === 'recovering' && <p role="status">正在更新存储状态…</p>}
      {phase === 'error' && <p role="alert" className="notice notice-error">{error}</p>}
      <div className="dialog-actions">
        <button type="button" className="button" disabled={phase === 'recovering'} onClick={close}>关闭</button>
        {phase === 'error' && <button type="button" className="button" disabled={disabled} onClick={() => void run(false)}>重新核对</button>}
        {phase === 'mismatch' && <button type="button" className="button primary" disabled={disabled} onClick={() => void run(true)}>{active ? '确认恢复存储' : '确认暂停存储'}</button>}
      </div>
    </Dialog>}
  </>
}
