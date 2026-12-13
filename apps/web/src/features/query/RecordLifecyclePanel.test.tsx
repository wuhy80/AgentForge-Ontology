import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ApiClient } from '../../lib/api'
import { RecordLifecyclePanel } from './RecordLifecyclePanel'

afterEach(cleanup)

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
