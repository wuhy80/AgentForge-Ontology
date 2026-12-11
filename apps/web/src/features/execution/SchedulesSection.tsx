import { useEffect, useRef, useState } from 'react'
import { RefreshCw } from 'lucide-react'
import { Dialog } from '../../components/Dialog'
import type { ApiClient } from '../../lib/api'
import type { ScheduleSummary, ScheduleTrigger } from '../../lib/types'
import { errorMessage } from '../query/query'
import { backlogLabels, scheduleTimingText } from './ScheduleDialog'

const triggerLabels: Record<ScheduleTrigger['outcome'], string> = {
  queued: '任务已入队', overlap: '上次任务仍在运行，本次已跳过', queue_full: '队列已满，本次已跳过',
  rejected: '会话、调用权限或定义不再满足触发条件', retrying: '暂时无法核对会话、权限或定义',
  missed: '已跳过积压的所有周期', waiting_overlap: '等待上次任务结束', waiting_queue: '等待队列空位',
}

export function SchedulesSection({ api, onOpenJob }: { api: ApiClient; onOpenJob: (id: string) => void }) {
  const [rules, setRules] = useState<ScheduleSummary[]>()
  const [supported, setSupported] = useState(false)
  const [revision, refresh] = useState(0)
  const [selected, setSelected] = useState<ScheduleSummary>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const active = useRef<AbortController | undefined>(undefined)
  useEffect(() => {
    const ctl = new AbortController()
    active.current = ctl
    setBusy(true); setError(''); setSelected(undefined)
    async function load() {
      const caps = await api.executionCapabilities(ctl.signal)
      if (ctl.signal.aborted) return
      setSupported(!!caps.scheduleModes?.length)
      if (!caps.scheduleModes?.length) { setRules(undefined); return }
      const result = await api.listSchedules(ctl.signal)
      if (!ctl.signal.aborted) setRules(result.data)
    }
    void load().catch((reason) => {
      if (!ctl.signal.aborted) { setRules(undefined); setError(errorMessage(reason)) }
    }).finally(() => { if (!ctl.signal.aborted) setBusy(false) })
    return () => { ctl.abort(); active.current?.abort() }
  }, [api, revision])

  async function stop() {
    if (!selected || busy) return
    const ctl = new AbortController()
    active.current = ctl
    setBusy(true); setError('')
    try {
      await api.stopSchedule(selected.id, ctl.signal)
      if (ctl.signal.aborted) return
      setRules((items) => items?.filter(({ id }) => id !== selected.id))
      setSelected(undefined)
    } catch (reason) {
      if (!ctl.signal.aborted) setError(errorMessage(reason))
    } finally { if (!ctl.signal.aborted) setBusy(false) }
  }
  if (!supported && !error) return null
  return <section className="card connections-list" aria-labelledby="job-schedules">
    <div className="connections-section-heading">
      <h2 id="job-schedules">周期规则</h2>
      <button type="button" className="button" disabled={busy} onClick={() => refresh((value) => value + 1)}><RefreshCw size={15} />刷新规则</button>
    </div>
    {error && !selected && <p className="notice notice-error" role="alert">{error}</p>}
    {busy && !selected && <p role="status" className="muted">正在读取周期规则…</p>}
    {rules?.length === 0 && !busy && <p className="empty-state">暂无周期规则。可在动作或函数的运行面板中创建。</p>}
    <ul>{rules?.map((rule) => <li key={rule.id}>
      <div className="connections-item-title"><strong>{scheduleTimingText(rule)}</strong></div>
      <div className="connections-item-detail">{rule.definitionId && <span>定义标识 {rule.definitionId}</span>}<span>规则标识 {rule.id}</span></div>
      <div className="connections-item-detail">
        {!rule.invalid && !!rule.delegationDays && <span>本人委托 · {rule.delegationDays} 天</span>}
        {!rule.invalid && <span>积压处理 · {backlogLabels[rule.backlogPolicy ?? 'coalesce']}</span>}
        {!rule.invalid && !(rule.lastTrigger && 'retryAt' in rule.lastTrigger) && <span>{rule.nextAt < rule.expiresAt ? `下次触发 ${new Date(rule.nextAt * 1000).toLocaleString()}` : '有效期内无后续触发'}</span>}
        <span>到期时间 {new Date(rule.expiresAt * 1000).toLocaleString()}</span>
      </div>
      {rule.lastTrigger && <div className="connections-item-detail">
        <span>最近触发 {new Date(rule.lastTrigger.dueAt * 1000).toLocaleString()}</span>
        <span>{triggerLabels[rule.lastTrigger.outcome]}</span>
        {'retryAt' in rule.lastTrigger && <span>{rule.lastTrigger.retryAt < rule.expiresAt
          ? `下次重试 ${new Date(rule.lastTrigger.retryAt * 1000).toLocaleString()}` : '到期前无重试机会'}</span>}
      </div>}
      <div className="connections-inline">
        {rule.lastTrigger?.outcome === 'queued' && <button className="button subtle" type="button" onClick={() => {
          if (rule.lastTrigger?.outcome === 'queued') onOpenJob(rule.lastTrigger.jobId)
        }}>查看本次任务</button>}
        <button className="button subtle" type="button" disabled={busy} onClick={() => { setError(''); setSelected(rule) }}>停止规则</button>
      </div>
    </li>)}</ul>
    {selected && <Dialog title="停止周期规则" description={scheduleTimingText(selected)} onClose={() => setSelected(undefined)} closeDisabled={busy}>
      <p>{!selected.invalid && selected.delegationDays
        ? '停止后撤销本规则的委托。排队任务无法开始，执行结果也将停止提供。'
        : '停止后不再触发新任务，已进入队列的任务可在任务记录中管理。'}</p>
      {error && <p className="notice notice-error" role="alert">{error}</p>}
      <div className="dialog-actions">
        <button type="button" className="button" disabled={busy} onClick={() => setSelected(undefined)}>返回</button>
        <button type="button" className="button danger" disabled={busy} onClick={() => void stop()}>确认停止规则</button>
      </div>
    </Dialog>}
  </section>
}
