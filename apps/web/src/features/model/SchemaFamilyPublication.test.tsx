import { useState } from 'react'
import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ApiError, SchemaFamilyApiError, type ApiClient } from '../../lib/api'
import type { DefinitionRecord, SchemaFamilyPublication } from '../../lib/types'
import { SchemaFamilyPublicationPanel, type FamilyPending } from './SchemaFamilyPublication'

afterEach(cleanup)
const record: DefinitionRecord = { status: 'draft', hasCurrent: true, etag: 'draft', definition: { id: 'root', tenantId: 't', categoryId: 'c', groupId: 'g', name: '设备', kind: 'schema', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [] } } }
const members = [{ definitionId: 'root', name: '设备', previousETag: 'old-root', etag: 'new-root', statements: ['ALTER TABLE root ADD COLUMN description TEXT'] }, { definitionId: 'child', name: '跨分类电机', previousETag: 'old-child', etag: 'new-child', statements: ['ALTER TABLE child ADD COLUMN description TEXT'] }]
const failed: SchemaFamilyPublication = { id: 'operation', rootId: 'root', tenantId: 't', planETag: 'plan', status: 'prepare_failed', error: '电机等待准备', members }
function fixture(overrides = {}, initial?: FamilyPending) {
  const api = { previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', members }), publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(503, 'prepare_failed', '等待恢复', failed)),
    resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...failed, status: 'succeeded' }), getSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...failed, planETag: 'saved-plan' }), ...overrides }
  const completed = vi.fn().mockResolvedValue(undefined)
  function Harness() {
    const [pending, setPending] = useState(initial)
    return <SchemaFamilyPublicationPanel api={api as unknown as ApiClient} record={record} pending={pending} dirty={false} disabled={false} onPending={setPending} onBusy={vi.fn()} onCompleted={completed} />
  }
  render(<Harness />)
  return { api, completed }
}
async function previewAndConfirm() {
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  const dialog = await screen.findByRole('dialog', { name: '继承族发布' })
  await within(dialog).findByText('跨分类电机')
  const publish = within(dialog).getByRole('button', { name: '确认发布整个继承族' })
  expect((publish as HTMLButtonElement).disabled).toBe(true)
  await userEvent.click(within(dialog).getByRole('checkbox'))
  await userEvent.click(publish)
  return dialog
}
it('完整范围显式确认后发布，失败后按原operation与计划恢复', async () => {
  const { api, completed } = fixture()
  const dialog = await previewAndConfirm()
  await within(dialog).findByText('电机等待准备')
  expect(api.publishSchemaFamily).toHaveBeenCalledWith('root', 'draft', 'plan')
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(completed).toHaveBeenCalledOnce())
  expect(screen.queryByRole('dialog', { name: '继承族发布' })).toBeNull()
  expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'plan')
  expect(api.previewSchemaFamily).toHaveBeenCalledOnce()
})
it('丢失首次发布回执时只重放原草稿与原计划', async () => {
  const { api } = fixture({ publishSchemaFamily: vi.fn().mockRejectedValue(new ApiError(0, 'network_error', '响应未确认')) })
  const dialog = await previewAndConfirm()
  await within(dialog).findByText('响应未确认')
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(api.publishSchemaFamily).toHaveBeenCalledTimes(2))
  expect(api.publishSchemaFamily.mock.calls).toEqual([['root', 'draft', 'plan'], ['root', 'draft', 'plan']])
})
it('从持久操作读取原计划后恢复，不要求原草稿仍存在', async () => {
  const { api, completed } = fixture({ resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...failed, planETag: 'saved-plan', status: 'succeeded' }) })
  await userEvent.click(screen.getByText('读取已有继承族操作'))
  await userEvent.type(screen.getByLabelText('操作 ID'), 'operation')
  await userEvent.click(screen.getByRole('button', { name: '读取操作状态' }))
  await screen.findByText('电机等待准备')
  await userEvent.click(screen.getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'saved-plan'))
  await waitFor(() => expect(completed).toHaveBeenCalledOnce())
  expect(api.publishSchemaFamily).not.toHaveBeenCalled()
})
it('拒绝缺失成员的预览，不显示可发布确认', async () => {
  const { api } = fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', members: [] }) })
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  await screen.findByText('继承族响应不完整，请重新核对操作状态。')
  expect(screen.queryByRole('button', { name: '确认发布整个继承族' })).toBeNull()
  expect(api.publishSchemaFamily).not.toHaveBeenCalled()
})
it('刷新被拒绝后隐藏旧成员详情，保留原操作身份供重新授权后恢复', async () => {
  const { api } = fixture({ getSchemaFamilyPublication: vi.fn().mockRejectedValue(new ApiError(403, 'forbidden', '继承族范围无权或不可用')) }, { draftETag: 'draft', planETag: 'plan', publication: failed })
  await userEvent.click(screen.getByRole('button', { name: '查看并恢复继承族发布' }))
  expect(screen.getByText('跨分类电机')).toBeTruthy()
  await userEvent.click(screen.getByRole('button', { name: '刷新状态' }))
  await screen.findByText('继承族范围无权或不可用')
  expect(screen.queryByText('跨分类电机')).toBeNull()
  expect(within(screen.getByRole('dialog')).getByText('operation')).toBeTruthy()
  expect(api.publishSchemaFamily).not.toHaveBeenCalled()
})
it.each([{ status: 409, code: 'schema_family_context_changed' }, { status: 412, code: 'precondition_failed' }, { status: 422, code: 'schema_family_addition_unsupported' }])('登记前明确拒绝 $status 后解除编辑暂停并要求重新预览', async ({ status, code }) => {
  fixture({ publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(status, code, '请重新预览')) })
  const dialog = await previewAndConfirm()
  await within(dialog).findByText('请重新预览')
  expect(within(dialog).queryByRole('button', { name: '继续原计划' })).toBeNull()
  expect(screen.getByRole('button', { name: '预览继承族计划' })).toBeTruthy()
})
it('无回执的403仍保留原计划，不能假定服务端尚未登记', async () => {
  fixture({ publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(403, 'schema_family_forbidden', '权限已变化')) })
  const dialog = await previewAndConfirm()
  await within(dialog).findByText('权限已变化')
  expect(within(dialog).getByRole('button', { name: '继续原计划' })).toBeTruthy()
  expect(screen.getByRole('button', { name: '查看并恢复继承族发布' })).toBeTruthy()
})
it('403空成员回执仍保留服务端操作ID，再授权后按原计划恢复', async () => {
  const { api, completed } = fixture({ publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(403, 'schema_family_forbidden', '权限已变化', { ...failed, members: [] })) })
  const dialog = await previewAndConfirm()
  await within(dialog).findByText('权限已变化')
  expect(within(dialog).getByText('operation')).toBeTruthy()
  expect(within(dialog).queryByText('跨分类电机')).toBeNull()
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(completed).toHaveBeenCalledOnce())
  expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'plan')
})
