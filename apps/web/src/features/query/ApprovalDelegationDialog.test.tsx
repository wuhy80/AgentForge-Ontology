import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ApiClient } from '../../lib/api'
import { ApprovalDelegationDialog } from './ApprovalDelegationDialog'

afterEach(cleanup)

it('委托重试保留原键与强ETag，明确提交截止时刻', async () => {
  const api = { approvalDelegations: vi.fn().mockResolvedValue({ data: [], hasMore: false }), changeApprovalDelegation: vi.fn().mockRejectedValueOnce(new Error('网络中断')).mockResolvedValue({ approvalId: 'task', etag: 'next' }) }
  const done = vi.fn()
  render(<ApprovalDelegationDialog api={api as unknown as ApiClient} schemaId="model" recordId="row" approval={{ id: 'task', etag: 'before' }} mode="grant" onClose={vi.fn()} onChanged={done} />)
  await userEvent.type(screen.getByLabelText('受托人 UUID'), '00000000-0000-4000-8000-000000000001')
  await userEvent.type(screen.getByLabelText('委托说明'), '休假期间代办')
  await userEvent.click(screen.getByRole('button', { name: /^确认委托$/ }))
  await screen.findByRole('alert')
  await userEvent.click(screen.getByRole('button', { name: /^确认委托$/ }))
  expect(done).toHaveBeenCalledOnce()
  expect(api.changeApprovalDelegation.mock.calls[0][3]).toBe('before')
  expect(api.changeApprovalDelegation.mock.calls[0][4]).toEqual(api.changeApprovalDelegation.mock.calls[1][4])
  expect(api.changeApprovalDelegation.mock.calls[0][4]).toMatchObject({ operation: 'grant', note: '休假期间代办', expiresAt: expect.stringMatching(/Z$/) })
})
