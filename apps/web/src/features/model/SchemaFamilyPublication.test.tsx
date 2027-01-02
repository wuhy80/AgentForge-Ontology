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
function fixture(overrides = {}, initial?: FamilyPending, supportedChanges: string[] = []) {
  const api = { previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', members }), publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(503, 'prepare_failed', '等待恢复', failed)),
    resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...failed, status: 'succeeded' }), getSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...failed, planETag: 'saved-plan' }), ...overrides }
  const completed = vi.fn().mockResolvedValue(undefined)
  function Harness() {
    const [pending, setPending] = useState(initial)
    return <SchemaFamilyPublicationPanel api={api as unknown as ApiClient} record={record} pending={pending} supportedChanges={supportedChanges} dirty={false} disabled={false} onPending={setPending} onBusy={vi.fn()} onCompleted={completed} />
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
it('逐模型复制使用独立类型及一次性说明，恢复保留原计划', async () => {
  const copyMembers = members.map(item => ({ ...item, statements: ['ALTER TABLE managed ADD COLUMN copied TEXT', 'UPDATE managed SET copied=source, etag=UUID() WHERE tenant_id=?'] }))
  const copy = { ...failed, changeKind: 'copy-v1', members: copyMembers }
  const { api } = fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'copy-v1', members: copyMembers }), publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(503, 'prepare_failed', '等待恢复', copy)), resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...copy, status: 'succeeded' }) }, undefined, ['copy-v1'])
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  const dialog = await screen.findByRole('dialog')
  await within(dialog).findByText('逐模型复制一次，保留来源字段')
  expect(dialog.textContent).toContain('后代不继承持续复制规则')
  expect(dialog.textContent).toContain('来源字段需逐模型具备全记录读取权限')
  const confirm = within(dialog).getByRole('checkbox')
  expect((confirm as HTMLInputElement).checked).toBe(false)
  await userEvent.click(confirm)
  await userEvent.click(within(dialog).getByRole('button', { name: '确认发布整个继承族' }))
  await within(dialog).findByText('电机等待准备')
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'plan'))
  expect(api.previewSchemaFamily).toHaveBeenCalledOnce()
})
it('抽象转换说明存量阻断及后代设置保持，并使用同一原操作恢复', async () => {
  const abstractMembers = members.map(item => ({ ...item, statements: [] }))
  const publication = { ...failed, changeKind: 'abstract-v1', members: abstractMembers }
  const { api } = fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'abstract-v1', members: abstractMembers }), publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(503, 'prepare_failed', '等待恢复', publication)), resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...publication, status: 'succeeded' }) }, undefined, ['abstract-v1'])
  const dialog = await previewAndConfirm()
  expect(dialog.textContent).toContain('仅转换根模型的抽象性质')
  expect(dialog.textContent).toContain('后代保留各自设置')
  expect(dialog.textContent).toContain('不会自动删除或移动记录')
  await within(dialog).findByText('电机等待准备')
  expect(within(dialog).getAllByText('查看修订摘要')).toHaveLength(2)
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'plan'))
})
it('换父预览核对新旧祖先，撤权后清除祖先详情并保留原操作', async () => {
  const ancestors = [{ definitionId: 'old-base', name: '旧设备父类', etag: 'old-context', role: 'old-ancestor' }, { definitionId: 'new-base', name: '新资源父类', etag: 'new-context', role: 'new-ancestor' }]
  const publication = { ...failed, changeKind: 'reparent-v1', ancestors }
  const { api } = fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'reparent-v1', members, ancestors }), publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(503, 'prepare_failed', '等待恢复', publication as SchemaFamilyPublication)), getSchemaFamilyPublication: vi.fn().mockRejectedValue(new SchemaFamilyApiError(403, 'schema_family_forbidden', '祖先权限已变化', { ...publication, members: [], ancestors: [] } as SchemaFamilyPublication)) }, undefined, ['reparent-v1'])
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  const dialog = await screen.findByRole('dialog')
  await within(dialog).findByText('更换父模型，保留全部旧字段和来源')
  await userEvent.click(within(dialog).getByText('核对新旧祖先与固定摘要'))
  expect(within(dialog).getByRole('table', { name: '换父祖先上下文' }).textContent).toContain('旧设备父类')
  expect(dialog.textContent).toContain('new-context')
  await userEvent.click(within(dialog).getByRole('checkbox'))
  await userEvent.click(within(dialog).getByRole('button', { name: '确认发布整个继承族' }))
  await within(dialog).findByText('电机等待准备')
  await userEvent.click(within(dialog).getByRole('button', { name: '刷新状态' }))
  await within(dialog).findByText('祖先权限已变化')
  expect(within(dialog).queryByText('旧设备父类')).toBeNull()
  expect(within(dialog).queryByText('新资源父类')).toBeNull()
  expect(within(dialog).getByText('operation')).toBeTruthy()
  expect(api.publishSchemaFamily).toHaveBeenCalledOnce()
})
it('换父缺少完整祖先证据时不开放发布', async () => {
  fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'reparent-v1', members }) }, undefined, ['reparent-v1'])
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  await screen.findByText('换父计划缺少完整新旧祖先证据，请重新预览。')
  expect(screen.queryByRole('button', { name: '确认发布整个继承族' })).toBeNull()
})
it('丢失首次发布回执时先只读定位再显式恢复，不重发发布请求', async () => {
  const lookup = vi.fn().mockResolvedValue(failed)
  const { api } = fixture({ lookupSchemaFamilyPublication: lookup, publishSchemaFamily: vi.fn().mockRejectedValue(new ApiError(0, 'network_error', '响应未确认')) })
  const dialog = await previewAndConfirm()
  await within(dialog).findByText('响应未确认')
  expect(within(dialog).queryByRole('button', { name: '继续原计划' })).toBeNull()
  await userEvent.click(within(dialog).getByRole('button', { name: '查找原操作' }))
  expect(lookup).toHaveBeenCalledWith('root', 'plan')
  expect(api.resumeSchemaFamilyPublication).not.toHaveBeenCalled()
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  expect(api.publishSchemaFamily).toHaveBeenCalledOnce()
  expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'plan')
})
it('无待处理记录时可按计划摘要找回操作，摘要不匹配时拒绝恢复', async () => {
  const plan = 'f'.repeat(64)
  const lookup = vi.fn().mockResolvedValueOnce(failed).mockResolvedValue({ ...failed, planETag: plan, status: 'activation_pending' })
  const { api } = fixture({ lookupSchemaFamilyPublication: lookup })
  await userEvent.click(screen.getByText('读取已有继承族操作'))
  const button = screen.getByRole('button', { name: '按摘要查找' }) as HTMLButtonElement
  expect(button.disabled).toBe(true)
  await userEvent.type(screen.getByLabelText('计划摘要'), plan)
  await userEvent.click(button)
  expect(screen.queryByRole('button', { name: '继续原计划' })).toBeNull()
  await userEvent.click(screen.getByRole('button', { name: '关闭' }))
  await userEvent.click(button)
  expect(lookup).toHaveBeenCalledWith('root', plan)
  expect(screen.getByRole('list', { name: '整族发布进度' }).querySelector('[aria-current]')?.textContent).toContain('统一激活')
  expect(api.publishSchemaFamily).not.toHaveBeenCalled()
  expect(api.resumeSchemaFamilyPublication).not.toHaveBeenCalled()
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
  expect(within(dialog).getByRole('button', { name: '查找原操作' })).toBeTruthy()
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
it('定义更新空存储计划可确认与恢复，能力文案明确仍需全族暂停', async () => {
  const metadataMembers = members.map(member => ({ ...member, status: 'preview', statements: [] }))
  const publication = { ...failed, changeKind: 'metadata-v1', members: metadataMembers }
  const { api, completed } = fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'metadata-v1', members: metadataMembers }),
    publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(503, 'pending', '等待恢复', publication)),
    resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...publication, status: 'succeeded' }) }, undefined, ['safe-additions', 'metadata-v1'])
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  const dialog = await screen.findByRole('dialog', { name: '继承族发布' })
  await within(dialog).findByText('仅更新定义，不修改表结构或业务记录')
  expect(dialog.textContent).toContain('整个族仍会短暂停止读写')
  expect(dialog.textContent).toContain('统一更新字段、索引展示名与已有虚拟公式输入')
  expect(within(dialog).getAllByText('没有存储语句')).toHaveLength(2)
  await userEvent.click(within(dialog).getByRole('checkbox'))
  await userEvent.click(within(dialog).getByRole('button', { name: '确认发布整个继承族' }))
  await within(dialog).findByText('电机等待准备')
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(completed).toHaveBeenCalledOnce())
  expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'plan')
})
it('旧能力不宣称定义更新，未知更新类型明确拒绝', async () => {
  fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'unknown', members }) })
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  const dialog = await screen.findByRole('dialog', { name: '继承族发布' })
  await within(dialog).findByText('当前工作台不支持此继承族更新类型，请升级后再核对原操作。')
  expect(dialog.textContent).not.toContain('统一更新字段、索引展示名')
  expect(dialog.textContent).not.toContain('无损扩型与索引字段切换')
  expect(within(dialog).queryByRole('button', { name: '确认发布整个继承族' })).toBeNull()
})
it('扩型计划展示存储语句和记录重读提示，并按原类型恢复', async () => {
  const alterationMembers = members.map(member => ({ ...member, status: 'preview', statements: [`ALTER TABLE ${member.definitionId} MODIFY COLUMN title TEXT, DROP INDEX old_index, ADD INDEX old_index (other_field)`] }))
  const publication = { ...failed, changeKind: 'alteration-v1', members: alterationMembers }
  const { api, completed } = fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'alteration-v1', members: alterationMembers }),
    publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(503, 'pending', '等待恢复', publication)),
    resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...publication, status: 'succeeded' }) }, undefined, ['safe-additions', 'metadata-v1', 'alteration-v1'])
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  const dialog = await screen.findByRole('dialog', { name: '继承族发布' })
  await within(dialog).findByText('无损扩型与索引字段切换', { exact: true })
  expect(dialog.textContent).toContain('保存修改前请重新读取记录')
  expect(dialog.textContent).toContain('仅切换索引字段时不轮换记录凭证')
  expect(dialog.textContent).not.toContain('仅更新定义，不修改表结构或业务记录')
  await userEvent.click(within(dialog).getAllByText('1 条存储语句')[0])
  expect(within(dialog).getByText(/ALTER TABLE root MODIFY COLUMN/)).toBeTruthy()
  await userEvent.click(within(dialog).getByRole('checkbox'))
  await userEvent.click(within(dialog).getByRole('button', { name: '确认发布整个继承族' }))
  await within(dialog).findByText('电机等待准备')
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(completed).toHaveBeenCalledOnce())
  expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'plan')
})
it('扩型恢复拒绝被替换为其他种类的回执，仍保留原操作待核对', async () => {
  const initial = { draftETag: 'draft', planETag: 'plan', changeKind: 'alteration-v1', publication: { ...failed, changeKind: 'alteration-v1' } }
  const { completed } = fixture({ resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...failed, changeKind: 'metadata-v1', status: 'succeeded' }) }, initial, ['alteration-v1'])
  await userEvent.click(screen.getByRole('button', { name: '查看并恢复继承族发布' }))
  await userEvent.click(screen.getByRole('button', { name: '继续原计划' }))
  await screen.findByText('继承族更新类型与原计划不匹配，请核对原发布状态。')
  expect(completed).not.toHaveBeenCalled()
  expect(screen.getByRole('button', { name: '继续原计划' })).toBeTruthy()
})
it('退役保留值并说明必须在后续计划移除，不要求数据移除确认', async () => {
  const retiredMembers = members.map(member => ({ ...member, statements: [] }))
  fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'retirement-v1', members: retiredMembers }) }, undefined, ['safe-additions', 'retirement-v1', 'removal-v1'])
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  const dialog = await screen.findByRole('dialog', { name: '继承族发布' })
  await within(dialog).findByText('先退役，保留已有值')
  expect(dialog.textContent).toContain('不能在同一份计划中退役并删除')
  expect(dialog.textContent).toContain('记录并发凭证保持')
  expect(within(dialog).getAllByRole('checkbox')).toHaveLength(1)
})
it('移除需要独立且默认未勾选的不可撤回确认，原操作恢复无需重复发布', async () => {
  const removalMembers = members.map(member => ({ ...member, statements: [`ALTER TABLE ${member.definitionId} DROP COLUMN legacy`] }))
  const publication = { ...failed, changeKind: 'removal-v1', members: removalMembers }
  const { api, completed } = fixture({ previewSchemaFamily: vi.fn().mockResolvedValue({ rootId: 'root', etag: 'plan', changeKind: 'removal-v1', members: removalMembers }),
    publishSchemaFamily: vi.fn().mockRejectedValue(new SchemaFamilyApiError(503, 'pending', '等待恢复', publication)),
    resumeSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...publication, status: 'succeeded' }) }, undefined, ['safe-additions', 'retirement-v1', 'removal-v1'])
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  const dialog = await screen.findByRole('dialog', { name: '继承族发布' })
  await within(dialog).findByText('永久移除已退役普通列')
  expect(dialog.textContent).toContain('不会清除变更历史或备份中的既有内容')
  const confirmations = within(dialog).getAllByRole('checkbox') as HTMLInputElement[]
  expect(confirmations.every(input => !input.checked)).toBe(true)
  const publish = within(dialog).getByRole('button', { name: '确认移除整个继承族的列' }) as HTMLButtonElement
  expect(publish.disabled).toBe(true)
  await userEvent.click(confirmations[0]); expect(publish.disabled).toBe(true)
  await userEvent.click(confirmations[1]); expect(publish.disabled).toBe(false)
  await userEvent.click(publish)
  await within(dialog).findByText('电机等待准备')
  await userEvent.click(within(dialog).getByRole('button', { name: '继续原计划' }))
  await waitFor(() => expect(completed).toHaveBeenCalledOnce())
  expect(api.resumeSchemaFamilyPublication).toHaveBeenCalledWith('operation', 'plan')
  expect(api.publishSchemaFamily).toHaveBeenCalledOnce()
})

it('手动读取遇到未知状态时不沿用旧预览确认或允许恢复', async () => {
  const { api } = fixture({ getSchemaFamilyPublication: vi.fn().mockResolvedValue({ ...failed, status: 'unknown' }) })
  await userEvent.click(screen.getByRole('button', { name: '预览继承族计划' }))
  await userEvent.click(await screen.findByRole('checkbox'))
  await userEvent.click(screen.getByRole('button', { name: '关闭' }))
  await userEvent.click(screen.getByText('读取已有继承族操作'))
  await userEvent.type(screen.getByLabelText('操作 ID'), 'operation')
  await userEvent.click(screen.getByRole('button', { name: '读取操作状态' }))
  await screen.findByText('发布状态未知，请核对原操作。')
  expect(screen.queryByRole('button', { name: '确认发布整个继承族' })).toBeNull()
  expect(screen.queryByRole('button', { name: '继续原计划' })).toBeNull()
  expect(api.publishSchemaFamily).not.toHaveBeenCalled()
})
