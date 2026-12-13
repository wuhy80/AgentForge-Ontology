import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ApiClient } from '../../lib/api'
import { RecordLifecyclePanel } from './RecordLifecyclePanel'

afterEach(cleanup)

it('会签显示当前进度，通过后刷新为等待其他办理人', async () => {
  const view = { stages: [{ id: 'review', name: '会签' }], stageId: 'review', transitions: [], available: [], history: [], approvals: [{ id: 'task', mode: 'all', pending: 2, approved: 0, canDecide: true }] }
  const api = { getRecordLifecycle: vi.fn().mockResolvedValueOnce(view).mockResolvedValue({ ...view, approvals: [{ id: 'task', mode: 'all', pending: 1, approved: 1, canDecide: false }] }), decideStageApproval: vi.fn().mockResolvedValue(undefined) }
  render(<RecordLifecyclePanel api={api as unknown as ApiClient} schemaId="model" recordId="record" />)
  expect(await screen.findByText('会签 · 已通过 0 人 · 待办理 2 人')).toBeTruthy()
  await userEvent.type(screen.getByLabelText('审批意见'), '已核对')
  await userEvent.click(screen.getByRole('button', { name: /^通过$/ }))
  await screen.findByText('会签 · 已通过 1 人 · 待办理 1 人')
  expect(screen.queryByRole('button', { name: /^通过$/ })).toBeNull()
  await waitFor(() => expect(api.decideStageApproval).toHaveBeenCalledWith('model', 'record', 'task', 'approve', '已核对', expect.any(AbortSignal)))
})
