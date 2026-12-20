import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ApiClient } from '../../lib/api'
import { RecordLifecyclePanel } from './RecordLifecyclePanel'

afterEach(cleanup)

const submitted = { id: 'submit', name: '提交审批', from: 'draft', to: 'review', at: '2026-12-13T00:00:00Z' }
const pendingReview = {
  stages: [{ id: 'draft', name: '草稿' }, { id: 'review', name: '审批' }, { id: 'done', name: '完成' }], stageId: 'review',
  transitions: [{ id: 'finish', name: '完成办理', from: 'review', to: 'done' }], available: [],
  approvals: [{ id: 'task', canDecide: false }],
}

it('待审批且无可用流转时仍按历史条目补发通知，成功后重读流程', async () => {
  const failed = { ...submitted, notificationFailed: true, notificationFailureCode: 'authorization_unavailable', notificationRetryAllowed: true }
  const api = {
    getRecordLifecycle: vi.fn().mockResolvedValueOnce({ ...pendingReview, history: [failed] })
      .mockResolvedValue({ ...pendingReview, history: [submitted] }),
    retryRecordNotification: vi.fn().mockResolvedValue(undefined),
  }
  render(<RecordLifecyclePanel api={api as unknown as ApiClient} schemaId="model" recordId="record" />)
  await screen.findByText(/通知失败.*授权服务暂不可用/)
  expect(screen.getByText('等待办理人处理')).toBeTruthy()
  expect(screen.queryByRole('button', { name: '完成办理' })).toBeNull()
  await userEvent.click(screen.getByRole('button', { name: '重试通知' }))
  expect(api.retryRecordNotification).toHaveBeenCalledWith('model', 'record', 'submit', expect.any(AbortSignal))
  await waitFor(() => expect(screen.queryByText(/通知失败/)).toBeNull())
  expect(api.getRecordLifecycle).toHaveBeenCalledTimes(2)
  expect(screen.queryByRole('button', { name: '重试通知' })).toBeNull()
  expect(screen.getByText('提交审批 · 草稿 → 审批')).toBeTruthy()
  expect(screen.getByText('等待办理人处理')).toBeTruthy()
})

it('通知失败与当前重试权限须在同一条历史中同时成立，不借用计算或流转权限', async () => {
  const history = [
    { ...submitted, notificationFailed: true, notificationFailureCode: 'lifecycle_notice_budget', notificationRetryAllowed: false,
      compute: { status: 'failed', retryAllowed: true } },
    { ...submitted, id: 'other', notificationFailed: true, notificationFailureCode: 'unknown_internal_code' },
    { ...submitted, id: 'delivered', notificationRetryAllowed: true },
  ]
  const api = { getRecordLifecycle: vi.fn().mockResolvedValue({ ...pendingReview, approvals: [], available: ['finish'], history }) }
  render(<RecordLifecyclePanel api={api as unknown as ApiClient} schemaId="model" recordId="record" />)
  await screen.findByText(/通知失败.*接收人数超出检查上限/)
  expect(screen.getAllByText(/通知失败/)).toHaveLength(2)
  expect(screen.getByText(/通知失败.*站内通知未送达/)).toBeTruthy()
  expect(screen.queryByText(/unknown_internal_code/)).toBeNull()
  expect(screen.getByRole('button', { name: '完成办理' })).toBeTruthy()
  expect(screen.getByRole('button', { name: '重试计算' })).toBeTruthy()
  expect(screen.queryByRole('button', { name: '重试通知' })).toBeNull()
})

it('补发被拒时保留失败提示，刷新后按最新权限隐藏重试入口', async () => {
  const failed = { ...submitted, notificationFailed: true, notificationFailureCode: 'authorization_changed' }
  const api = {
    getRecordLifecycle: vi.fn().mockResolvedValueOnce({ ...pendingReview, history: [{ ...failed, notificationRetryAllowed: true }] })
      .mockResolvedValue({ ...pendingReview, history: [failed] }),
    retryRecordNotification: vi.fn().mockRejectedValue(new Error('无权补发通知')),
  }
  render(<RecordLifecyclePanel api={api as unknown as ApiClient} schemaId="model" recordId="record" />)
  await userEvent.click(await screen.findByRole('button', { name: '重试通知' }))
  expect((await screen.findByRole('alert')).textContent).toContain('无权补发通知')
  expect(api.getRecordLifecycle).toHaveBeenCalledTimes(1)
  expect(screen.getByText(/通知失败.*投递期间权限发生变化/)).toBeTruthy()
  await userEvent.click(screen.getByRole('button', { name: '刷新流程' }))
  await waitFor(() => expect(screen.queryByRole('button', { name: '重试通知' })).toBeNull())
  expect(screen.getByText(/通知失败.*投递期间权限发生变化/)).toBeTruthy()
})

it('提交人可查看自动催办进度并按当前凭证停止', async () => {
  const api = {
    getRecordLifecycle: vi.fn().mockResolvedValue({ stages: [{ id: 'review', name: '审批' }], stageId: 'review', history: [] }),
    recordApprovals: vi.fn().mockResolvedValue({ data: [{ id: 'task', etag: 'current', assignee: '办理人', submittedAt: '2026-12-13T00:00:00Z', state: 'pending', autoReminder: { status: 'active', sent: 1, limit: 3, canStop: true } }] }),
    stopApprovalReminders: vi.fn().mockResolvedValue(undefined),
  }
  render(<RecordLifecyclePanel api={api as unknown as ApiClient} schemaId="model" recordId="record" />)
  await userEvent.click(await screen.findByRole('button', { name: /^查看审批记录$/ }))
  await userEvent.click(await screen.findByRole('button', { name: /^停止第1项自动催办$/ }))
  await screen.findByText('自动催办：已停止 · 已提醒 1/3 次')
  expect(api.stopApprovalReminders).toHaveBeenCalledWith('model', 'record', 'task', 'current', expect.any(AbortSignal))
})

it('催办重试保留幂等键，成功后显示发送间隔', async () => {
  const view = { stages: [{ id: 'review', name: '会签' }], stageId: 'review', transitions: [], history: [] }
  const api = {
    getRecordLifecycle: vi.fn().mockResolvedValue(view),
    recordApprovals: vi.fn().mockResolvedValue({ data: [{ id: 'task', etag: 'task-etag', assignee: '办理人', state: 'pending', submittedAt: '2026-12-13T00:00:00Z', canRemind: true }] }),
    remindStageApproval: vi.fn().mockRejectedValueOnce(new Error('网络中断')).mockResolvedValue({ id: 'notice', nextAllowedAt: '2026-12-13T00:05:00Z' }),
  }
  render(<RecordLifecyclePanel api={api as unknown as ApiClient} schemaId="model" recordId="record" />)
  await userEvent.click(await screen.findByRole('button', { name: /^查看审批记录$/ }))
  await userEvent.click(await screen.findByRole('button', { name: /^催办第1项审批$/ }))
  await screen.findByRole('alert')
  await userEvent.click(screen.getByRole('button', { name: /^催办第1项审批$/ }))
  await screen.findByText('已向当前办理人发送站内催办。')
  expect(api.remindStageApproval.mock.calls[0][4]).toBe(api.remindStageApproval.mock.calls[1][4])
  expect(api.remindStageApproval.mock.calls[0][3]).toBe('task-etag')
  expect(screen.queryByRole('button', { name: /^催办第1项审批$/ })).toBeNull()
  expect(screen.getByText(/下次可催办/)).toBeTruthy()
})

it('会签显示当前进度，通过后刷新为等待其他办理人', async () => {
  const view = { stages: [{ id: 'review', name: '会签' }], stageId: 'review', transitions: [], available: [], history: [], approvals: [{ id: 'task', mode: 'all', pending: 2, approved: 0, canDecide: true }] }
  const api = { getRecordLifecycle: vi.fn().mockResolvedValueOnce(view).mockResolvedValue({ ...view, approvals: [{ id: 'task', mode: 'all', pending: 1, approved: 1, canDecide: false }] }), decideStageApproval: vi.fn().mockResolvedValue(undefined) }
  render(<RecordLifecyclePanel api={api as unknown as ApiClient} schemaId="model" recordId="record" />)
  expect(await screen.findByText('会签 · 已通过 0 人 · 待办理 2 人')).toBeTruthy()
  await userEvent.type(screen.getByLabelText('审批意见'), '已核对')
  await userEvent.click(screen.getByRole('button', { name: /^通过$/ }))
  await screen.findByText('会签 · 已通过 1 人 · 待办理 1 人')
  expect(screen.queryByRole('button', { name: /^通过$/ })).toBeNull()
  await waitFor(() => expect(api.decideStageApproval).toHaveBeenCalledWith('model', 'record', 'task', 'approve', '已核对', expect.any(AbortSignal), undefined))
})
