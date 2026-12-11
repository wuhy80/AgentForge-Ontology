import { useEffect, useRef, useState } from 'react'
import { Dialog } from '../../components/Dialog'
import type { ApiClient } from '../../lib/api'
import type { ScheduleBacklogPolicy, ScheduleMode, ScheduleRequest, ScheduleSummary, Values } from '../../lib/types'
import { errorMessage } from '../query/query'

const labels: Record<ScheduleMode, string> = { interval: '固定间隔', daily: '每天', weekly: '每周', cron: 'CRON 表达式' }
const weekdays = ['星期一', '星期二', '星期三', '星期四', '星期五', '星期六', '星期日']
export const backlogLabels: Record<ScheduleBacklogPolicy, string> = {
  coalesce: '合并执行一次', skip_missed: '跳过积压批次', catch_up: '按计划逐期补跑',
}
const backlogDescriptions: Record<ScheduleBacklogPolicy, string> = {
  coalesce: '多个周期同时到期时只执行一次。上次任务未结束或队列已满时跳过本次。',
  skip_missed: '两个或更多周期同时到期时全部跳过，从下个未来时刻恢复。单期到期时如遇任务重叠或队列已满也会跳过。',
  catch_up: '按原计划时刻依次执行。上次任务未结束或队列已满时，保留该期并在 15 秒后重试，直至规则停止或到期。',
}

export function scheduleTimingText(rule: ScheduleSummary) {
  if (rule.invalid) return '规则配置损坏'
  if (rule.cron) return `CRON ${rule.cron.expression}（${rule.cron.timeZone}）`
  if (!rule.calendar) return `每 ${rule.everySeconds} 秒`
  const { at, timeZone, weekday } = rule.calendar
  return `${weekday ? '每周' + weekdays[weekday - 1].slice(2) : '每天'} ${at}（${timeZone}）`
}

export function ScheduleDialog({ api, definitionId, name, input, modes, backlogPolicies, maxDelegationDays = 0, onClose, onCreated }: {
  api: ApiClient; definitionId: string; name: string; input: Values; modes: ScheduleMode[]
  backlogPolicies: ScheduleBacklogPolicy[]; maxDelegationDays?: number
  onClose: () => void; onCreated: (rule: ScheduleSummary) => void
}) {
  const [mode, setMode] = useState(modes[0])
  const [backlogPolicy, setBacklogPolicy] = useState<ScheduleBacklogPolicy>(backlogPolicies[0] ?? 'coalesce')
  const [delegated, setDelegated] = useState(false)
  const [days, setDays] = useState('30')
  const [interval, setIntervalValue] = useState('300')
  const [at, setAt] = useState('09:00')
  const [timeZone, setTimeZone] = useState(() => Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC')
  const [weekday, setWeekday] = useState(1)
  const [expression, setExpression] = useState('0 9 * * 1-5')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const intent = useRef<{ signature: string; key: string } | undefined>(undefined)
  const active = useRef<AbortController | undefined>(undefined)
  useEffect(() => () => active.current?.abort(), [])
  async function create() {
    if (active.current) return
    const timing = mode === 'interval' ? { everySeconds: Number(interval) }
      : mode === 'cron' ? { cron: { expression: expression.trim(), timeZone: timeZone.trim() } }
      : { calendar: { at, timeZone: timeZone.trim(), ...(mode === 'weekly' ? { weekday } : {}) } }
    const body: ScheduleRequest = { definitionId, input, ...timing }
    if (delegated) body.delegationDays = Number(days)
    if (backlogPolicy !== 'coalesce') body.backlogPolicy = backlogPolicy
    const signature = JSON.stringify(body)
    if (intent.current?.signature !== signature) intent.current = { signature, key: crypto.randomUUID() }
    const controller = new AbortController()
    active.current = controller
    setBusy(true); setError('')
    try {
      const rule = await api.createSchedule(body, intent.current.key, controller.signal)
      if (!controller.signal.aborted) onCreated(rule)
    } catch (reason) {
      if (!controller.signal.aborted) setError(errorMessage(reason))
    } finally {
      active.current = undefined
      if (!controller.signal.aborted) setBusy(false)
    }
  }
  return <Dialog title="创建周期规则" description={name} onClose={onClose} closeDisabled={busy}>
    <form onSubmit={(event) => { event.preventDefault(); void create() }}>
      <p className="muted">{delegated ? '注销后仍按本人当前权限执行。可在「我的任务」停止委托，停止后运行中的任务也不能交付结果。' : '每次使用本次填写的运行参数。首次触发须早于当前会话到期时间，注销或会话到期后停止触发。'}</p>
      <fieldset className="model-fieldset" disabled={busy}>
        <label className="field">重复方式<select value={mode} onChange={(event) => setMode(event.target.value as ScheduleMode)}>
          {modes.map((value) => <option key={value} value={value}>{labels[value]}</option>)}
        </select></label>
        {mode === 'interval' ? <label className="field">间隔秒数<input type="number" min={60} max={86400} step={1} required value={interval} onChange={(e) => setIntervalValue(e.target.value)} /></label> : <>
          {mode === 'weekly' && <label className="field">触发星期<select value={weekday} onChange={(e) => setWeekday(Number(e.target.value))}>
            {weekdays.map((label, index) => <option key={label} value={index + 1}>{label}</option>)}
          </select></label>}
          {mode === 'cron' ? <>
            <label className="field">CRON 表达式<input type="text" required maxLength={256} value={expression} autoComplete="off" spellCheck={false}
              aria-describedby="schedule-cron-format" onChange={(e) => setExpression(e.target.value)} /></label>
            <p id="schedule-cron-format" className="muted">依次填写分、时、日、月、星期（0 为周日）。例如 <code>0 9 * * 1-5</code> 表示周一至周五 09:00。</p>
          </> : <label className="field">当地时间<input type="time" required value={at} onChange={(e) => setAt(e.target.value)} /></label>}
          <label className="field">时区<input required maxLength={128} value={timeZone} placeholder="Asia/Shanghai" onChange={(e) => setTimeZone(e.target.value)} /></label>
        </>}
        {!!backlogPolicies.length && <>
          <label className="field">积压处理<select value={backlogPolicy} aria-describedby="schedule-backlog-description"
            onChange={(event) => setBacklogPolicy(event.target.value as ScheduleBacklogPolicy)}>
            {backlogPolicies.map((value) => <option key={value} value={value}>{backlogLabels[value]}</option>)}
          </select></label>
          <p id="schedule-backlog-description" className="muted">{backlogDescriptions[backlogPolicy]}</p>
        </>}
        {maxDelegationDays > 0 && <>
          <label className="model-checkbox"><input type="checkbox" checked={delegated} onChange={(event) => setDelegated(event.target.checked)} />委托到期前持续执行</label>
          {delegated && <label className="field">委托天数<input type="number" required min={1} max={maxDelegationDays} step={1} value={days} onChange={(event) => setDays(event.target.value)} /></label>}
        </>}
      </fieldset>
      {error && <p className="notice notice-error" role="alert">{error}</p>}
      <div className="dialog-actions">
        <button className="button" type="button" disabled={busy} onClick={onClose}>返回</button>
        <button className="button primary" type="submit" disabled={busy}>保存周期规则</button>
      </div>
    </form>
  </Dialog>
}
