import { useEffect, useRef, useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { Invocation, RecordLifecycle } from '../../lib/types'
import { errorMessage } from './query'
import { ApprovalTransferDialog } from './ApprovalTransferDialog'
import { ApprovalDelegationDialog } from './ApprovalDelegationDialog'

const statusLabel: Record<string, string> = {
  pending: '等待投递', queued: '等待执行', running: '计算中', succeeded: '已完成',
  failed: '失败', timed_out: '超时', canceled: '已取消', interrupted: '已中断',
}

const failureLabel: Record<string, string> = {
  authorization_or_definition_changed: '会话、权限或定义已变更',
  unauthenticated: '原操作者会话已失效',
  forbidden: '原操作者无权调用当前函数',
  browser_session_required: '需要原操作者通过工作台重试',
  lifecycle_binding_changed: '目标阶段的计算绑定已变更',
  delivery_expired: '投递服务长时间不可用',
  invalid_lifecycle_event: '流转事件损坏，无法重试',
  job_expired: '本次任务的授权已过期',
  job_retry_exhausted: '已达到任务时限或尝试次数',
  job_history_expired: '任务记录已超过保留期限',
  invalid_output: '函数输出不符合定义',
  python_error: 'Python 源码执行失败',
  runtime_unavailable: '运行器暂不可用',
}

function notificationFailure(code?: string) {
  switch (code) {
    case 'authorization_unavailable': return '授权服务暂不可用'
    case 'authorization_changed': return '投递期间权限发生变化'
    case 'lifecycle_notice_budget': return '接收人数超出检查上限'
    default: return '站内通知未送达'
  }
}

export function RecordLifecyclePanel({ api, schemaId, recordId }: {
  api: ApiClient
  schemaId: string
  recordId: string
}) {
  const [view, setView] = useState<RecordLifecycle>()
  const [result, setResult] = useState<Invocation>()
  const [error, setError] = useState('')
  const [reviewNote, setReviewNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [refresh, setRefresh] = useState(0)
  const [transfer, setTransfer] = useState<{ approval: NonNullable<RecordLifecycle['approvals']>[number]; edit: boolean }>()
  const [delegation, setDelegation] = useState<{ approval: { id: string; etag?: string; delegateId?: string }; mode: 'grant' | 'revoke' | 'history' }>()
  const [approvalRecords, setApprovalRecords] = useState<Awaited<ReturnType<ApiClient['recordApprovals']>>>()
  const [reminderStatus, setReminderStatus] = useState('')
  const reminderIntents = useRef(new Map<string, { etag: string; key: string }>())
  const actions = useRef<AbortController | null>(null)
  useEffect(() => () => actions.current?.abort(), [])

  useEffect(() => {
    const controller = new AbortController()
    let timer: ReturnType<typeof setTimeout>
    async function load() {
      try {
        const current = await api.getRecordLifecycle(schemaId, recordId, controller.signal)
        if (controller.signal.aborted) return
        setView(current)
        if (current.history.some(({ compute }) => compute && ['pending', 'queued', 'running'].includes(compute.status))) {
          timer = setTimeout(() => void load(), 4000)
        }
      } catch (reason) {
        if (!controller.signal.aborted) {
          setView(undefined)
          setResult(undefined)
          setError(errorMessage(reason))
        }
      }
    }
    void load()
    return () => { controller.abort(); clearTimeout(timer) }
  }, [api, schemaId, recordId, refresh])

  async function act(operation: (signal: AbortSignal) => Promise<void>) {
    if (actions.current) return
    const controller = new AbortController()
    actions.current = controller
    setBusy(true)
    setError('')
    try {
      await operation(controller.signal)
    } catch (reason) {
      if (!controller.signal.aborted) setError(errorMessage(reason))
    } finally {
      if (!controller.signal.aborted) setBusy(false)
      actions.current = null
    }
  }

  function reload() {
    setError('')
    setReminderStatus('')
    setResult(undefined)
    setApprovalRecords(undefined)
    setRefresh((value) => value + 1)
  }

  const stageName = (id: string) => view?.stages.find((stage) => stage.id === id)?.name ?? '未知阶段'
  return <section aria-label="记录流程">
    <div className="query-actions">
      <h3>记录流程</h3>
      <button type="button" className="button subtle" onClick={reload} disabled={busy}>刷新流程</button>
    </div>
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    {!view && !error && <p role="status" className="muted">正在读取流程…</p>}
    {view && <>
      <p>当前阶段 <strong>{stageName(view.stageId)}</strong></p>
      <div className="query-actions">
        {view.transitions?.filter(({ id }) => view.available?.includes(id)).map(({ id, name }) =>
          <button key={id} type="button" className="button" disabled={busy} onClick={() => void act(async (signal) => {
            await api.transitionRecord(schemaId, recordId, id, signal)
            if (!signal.aborted) reload()
          })}>{name}</button>)}
      </div>
      {view.approvals?.map((approval) => <div className="query-instance-field" key={approval.id}>
        <h4>阶段审批待办</h4>
        {approval.mode && <p className="muted">{approval.mode === 'all' ? '会签' : '或签'} · 已通过 {approval.approved ?? 0} 人 · 待办理 {approval.pending ?? 1} 人</p>}
        {approval.etag && <div className="query-actions">
          {approval.canTransfer && <button type="button" className="button" disabled={busy} onClick={() => setTransfer({ approval, edit: true })}>转派</button>}
          {approval.canDelegate && <button type="button" className="button" disabled={busy} onClick={() => setDelegation({ approval, mode: 'grant' })}>委托办理</button>}
          {approval.canRevokeDelegation && <button type="button" className="button" disabled={busy} onClick={() => setDelegation({ approval, mode: 'revoke' })}>撤回委托</button>}
          <button type="button" className="button subtle" disabled={busy} onClick={() => setDelegation({ approval, mode: 'history' })}>委托记录</button>
          <button type="button" className="button subtle" disabled={busy} onClick={() => setTransfer({ approval, edit: false })}>转派轨迹</button>
        </div>}
        {approval.delegateId && <p className="muted" style={{ overflowWrap: 'anywhere' }}>受托人 {approval.delegateId} · 截止 {new Date(approval.delegateUntil!).toLocaleString('zh-CN')}</p>}
        {approval.canDecide ? <>
          <label>审批意见<textarea className="field" value={reviewNote} maxLength={500}
            onChange={(event) => setReviewNote(event.target.value)} /></label>
          <div className="query-actions">
            {(['approve', 'return'] as const).map((decision) => <button key={decision} type="button"
              className={decision === 'approve' ? 'button primary' : 'button subtle'}
              disabled={busy || (decision === 'return' && !reviewNote.trim())}
              onClick={() => void act(async (signal) => {
                await api.decideStageApproval(schemaId, recordId, approval.id, decision, reviewNote, signal, approval.etag)
                if (!signal.aborted) { setReviewNote(''); reload() }
              })}>{decision === 'approve' ? '通过' : '退回'}</button>)}
          </div>
        </> : <p className="muted">等待办理人处理</p>}
      </div>)}
      <button type="button" className="button subtle" disabled={busy} onClick={() => void act(async signal => {
        setApprovalRecords(undefined)
        const records = await api.recordApprovals(schemaId, recordId, signal)
        if (!signal.aborted) setApprovalRecords(records)
      })}>查看审批记录</button>
      {approvalRecords && <section aria-label="审批记录">
        {!approvalRecords.data.length && <p className="muted">暂无参与的审批。</p>}
        {approvalRecords.data.map((entry, i) => <article key={entry.id} className="query-instance-field">
          <p>{({ pending: '待办理', approved: '已通过', returned: '已退回', cancelled: '本轮已结束' } as Record<string, string>)[entry.state] ?? entry.state} · {new Date(entry.submittedAt).toLocaleString('zh-CN')}</p>
          <p className="muted">办理人 {entry.assignee}</p>
          {entry.decidedBy && <p className="muted">实际决定人 {entry.decidedBy}</p>}
          {entry.note && <p>{entry.note}</p>}
          {entry.autoReminder && <div>
            <p>自动催办：{({ active: '进行中', completed: '已结束', stopped: '已停止', expired: '已到期' } as Record<string,string>)[entry.autoReminder.status] ?? entry.autoReminder.status} · 已提醒 {entry.autoReminder.sent}/{entry.autoReminder.limit} 次</p>
            {entry.autoReminder.nextAt && <p className="muted">下次提醒 {new Date(entry.autoReminder.nextAt).toLocaleString('zh-CN')}</p>}
            {entry.autoReminder.failureCode && <p className="muted">{entry.autoReminder.failureCode === 'authorization_denied' ? '权限已变化，等待重新核对。' : entry.autoReminder.failureCode === 'record_unavailable' ? '记录暂不可访问，稍后重试。' : '提醒暂未送达，稍后重试。'}</p>}
            {entry.autoReminder.canStop && <button type="button" className="button subtle" disabled={busy} aria-label={`停止第${i+1}项自动催办`} onClick={()=>void act(async signal=>{
              await api.stopApprovalReminders(schemaId,recordId,entry.id,entry.etag,signal)
              if(!signal.aborted) setApprovalRecords(current=>current && ({...current,data:current.data.map(item=>item.id===entry.id ? {...item,autoReminder:{...item.autoReminder!,status:'stopped',canStop:false,nextAt:undefined}}:item)}))
            })}>停止自动催办</button>}
          </div>}
          {entry.canRemind && <button type="button" className="button" disabled={busy} aria-label={`催办第${i + 1}项审批`} onClick={() => void act(async signal => {
            setReminderStatus('')
            let intent = reminderIntents.current.get(entry.id)
            if (!intent || intent.etag !== entry.etag) {
              intent = { etag: entry.etag, key: crypto.randomUUID() }
              reminderIntents.current.set(entry.id, intent)
            }
            const receipt = await api.remindStageApproval(schemaId, recordId, entry.id, entry.etag, intent.key, signal)
            if (signal.aborted) return
            setReminderStatus('已向当前办理人发送站内催办。')
            setApprovalRecords(current => current && ({ ...current, data: current.data.map(item => item.id === entry.id ? { ...item, canRemind: false, remindAfter: receipt.nextAllowedAt } : item) }))
            reminderIntents.current.delete(entry.id)
          })}>发送催办</button>}
          {entry.state === 'pending' && entry.remindAfter && <p className="muted">下次可催办：{new Date(entry.remindAfter).toLocaleString('zh-CN')}。到时可重新读取审批记录。</p>}
          <button type="button" className="button subtle" aria-label={`查看第${i + 1}项转派轨迹`} onClick={() => setTransfer({ approval: { id: entry.id, etag: entry.etag, canDecide: false }, edit: false })}>转派轨迹</button>
          <button type="button" className="button subtle" aria-label={`查看第${i + 1}项委托记录`} onClick={() => setDelegation({ approval: entry, mode: 'history' })}>委托记录</button>
        </article>)}
        {reminderStatus && <p role="status">{reminderStatus}</p>}
        <p className="muted">仅显示本人参与的最近50项审批。</p>
      </section>}
      <h4>流程历史</h4>
      {view.history.length === 0 && <p className="muted">暂无流程记录</p>}
      {view.history.map((run) => <div className="query-instance-field" key={run.id}>
        {run.automatic && <p className="muted">自动条件分支</p>}
        <p>{run.eventType === 'record.lifecycle.created' ? `创建记录 · ${stageName(run.to)}`
          : run.eventType === 'record.lifecycle.updated' ? `更新记录 · ${stageName(run.to)}`
          : run.eventType === 'record.lifecycle.link_created' ? `建立关系 · ${stageName(run.to)}`
          : run.eventType === 'record.lifecycle.link_deleted' ? `移除关系 · ${stageName(run.to)}`
          : `${run.name ?? '阶段流转'} · ${stageName(run.from)} → ${stageName(run.to)}`}</p>
        <time className="muted" dateTime={run.at}>{new Date(run.at).toLocaleString()}</time>
        {run.note && <p>{run.note}</p>}
        {run.notificationFailed === true && <div>
          <p className="notice query-warning" role="status">通知失败（{notificationFailure(run.notificationFailureCode)}）。本次流转已生效。</p>
          {run.notificationRetryAllowed === true && <button type="button" className="button subtle" disabled={busy} onClick={() => void act(async (signal) => {
            await api.retryRecordNotification(schemaId, recordId, run.id, signal)
            if (!signal.aborted) reload()
          })}>重试通知</button>}
        </div>}
        {run.compute && <div>
          <p role="status">阶段计算 {statusLabel[run.compute.status] ?? run.compute.status}
            {run.compute.failureCode && <>（{failureLabel[run.compute.failureCode] ?? run.compute.failureCode}）</>}</p>
          {run.compute.retryAllowed && <button type="button" className="button subtle" disabled={busy} onClick={() => void act(async (signal) => {
            await api.retryRecordCompute(schemaId, recordId, run.id, signal)
            if (!signal.aborted) reload()
          })}>重试计算</button>}
          {run.compute.status === 'succeeded' && run.compute.invocationId &&
            <button type="button" className="button subtle" disabled={busy} onClick={() => void act(async (signal) => {
              setResult(undefined)
              const invocation = await api.getInvocation(run.compute!.invocationId!, signal)
              if (!signal.aborted) setResult(invocation)
            })}>查看结果</button>}
          {result?.id === run.compute.invocationId && result?.output && <pre className="query-value query-lifecycle-result">{JSON.stringify(result.output, null, 2)}</pre>}
        </div>}
      </div>)}
      {view.truncated && <p className="muted">仅显示最近的流程记录</p>}
    </>}
    {transfer && <ApprovalTransferDialog api={api} schemaId={schemaId} recordId={recordId} approval={transfer.approval} edit={transfer.edit} onClose={() => setTransfer(undefined)} onTransferred={() => { setTransfer(undefined); reload() }} />}
    {delegation && <ApprovalDelegationDialog api={api} schemaId={schemaId} recordId={recordId} approval={delegation.approval} mode={delegation.mode} onClose={() => setDelegation(undefined)} onChanged={() => { setDelegation(undefined); reload() }} />}
  </section>
}
