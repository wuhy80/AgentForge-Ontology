import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ApiError, type ApiClient } from '../../lib/api'
import { ApprovalTransferDialog } from './ApprovalTransferDialog'

afterEach(cleanup)

it('回执不明时保留同一幂等键和强凭证重试', async () => {
  const api = { approvalTransfers: vi.fn().mockResolvedValue({ data: [], hasMore: false }), transferStageApproval: vi.fn().mockRejectedValueOnce(new ApiError(503, 'unavailable', '回执未确认')).mockResolvedValue({ etag: 'next' }) }
  const done = vi.fn()
  render(<ApprovalTransferDialog api={api as unknown as ApiClient} schemaId="model" recordId="record" approval={{ id: 'task', etag: 'before' }} edit onClose={vi.fn()} onTransferred={done} />)
  await userEvent.type(screen.getByLabelText('新办理人 UUID'), '00000000-0000-4000-8000-000000000001')
  await userEvent.type(screen.getByLabelText('转派说明'), '工作调整')
  await userEvent.click(screen.getByRole('button', { name: '确认转派' }))
  await screen.findByText('回执未确认')
  await userEvent.click(screen.getByRole('button', { name: '确认转派' }))
  await waitFor(() => expect(done).toHaveBeenCalledTimes(1))
  expect(api.transferStageApproval.mock.calls[0][3]).toBe('before')
  expect(api.transferStageApproval.mock.calls[1][4]).toEqual(api.transferStageApproval.mock.calls[0][4])
  expect(api.transferStageApproval.mock.calls[0][4].idempotencyKey).toMatch(/^[0-9a-f-]{36}$/)
})
