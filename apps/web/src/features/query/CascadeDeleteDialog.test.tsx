import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { ApiError, type ApiClient } from '../../lib/api'
import type { CascadeDeletePreview, DefinitionRecord } from '../../lib/types'
import { CascadeReceipts, validCascadePlan } from './CascadeDeleteDialog'
import { InstanceDialog } from './InstanceDialog'

afterEach(() => { cleanup(); vi.restoreAllMocks() })

const schema: DefinitionRecord = { status: 'active', etag: 'definition', definition: {
  id: 'notes', tenantId: 'tenant', groupId: 'g', categoryId: 'c', name: '笔记', kind: 'schema',
  schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: 'title', name: '标题', dataType: 'string' }] },
} }
const root = { schemaId: 'notes', id: 'root', etag: 'original', values: { title: 'private-title' } }
const result = { status: 'committed', committed: true, objectCount: 3, linkCount: 2 }
function preview(): CascadeDeletePreview {
  return { objectCount: 3, linkCount: 2, maxDepth: 2, confirmation: 'secret-confirmation', expiresAt: new Date(Date.now() + 300000).toISOString(),
    objects: [{ schemaId: 'notes', id: 'root', depth: 0 },
      { schemaId: 'parts', id: 'part', depth: 1, parentId: 'root', parentSchemaId: 'notes', linkId: 'contains', edgeId: 'first' },
      { schemaId: 'parts', id: 'child', depth: 2, parentId: 'part', parentSchemaId: 'parts', linkId: 'includes', edgeId: 'second' }] }
}
function fixture(allowed = true, mapped = false) {
  const api = {
    getInstance: vi.fn().mockResolvedValue(root),
    writeCapabilities: vi.fn().mockResolvedValue({ schemaId: 'notes', operations: [{ name: 'delete', allowed, writeFields: [] }] }),
    previewCascadeDelete: vi.fn().mockResolvedValue(preview()),
    cascadeDelete: vi.fn().mockResolvedValue(result),
    cascadeDeleteStatus: vi.fn().mockResolvedValue(result),
    deleteInstance: vi.fn().mockResolvedValue(undefined),
  }
  const model = structuredClone(schema)
  if (mapped) model.definition.schema!.storageBinding = { dataSourceId: 'external', table: 'notes', idColumn: 'id' }
  const props = { api: api as unknown as ApiClient, schema: model, instanceId: 'root', onChanged: vi.fn(), onClose: vi.fn(), onForbidden: vi.fn() }
  return { api, props }
}
const button = (name: string) => screen.getByRole('button', { name })
async function open() { fireEvent.click(await screen.findByRole('button', { name: '预览级联删除' })) }
async function confirm() {
  fireEvent.click(await screen.findByRole('checkbox', { name: /我已核对/ }))
  fireEvent.click(button('确认级联删除'))
}

it('核对根、广度顺序、父项、边、深度、数量和确认有效性，拒绝超限范围', () => {
  const plan = preview()
  const [a, b, c] = plan.objects
  expect(validCascadePlan(plan, root)).toBe(true)
  for (const change of [{ objectCount: 4 }, { linkCount: 3 }, { maxDepth: 1 }, { confirmation: '' }, { expiresAt: 'invalid' },
    { objects: [{ ...a, id: 'other' }, b, c] }, { objects: [a, c, b] }, { objects: [a, b, { ...c, parentId: 'root' }] },
    { objects: [a, b, { ...c, linkId: b.linkId, edgeId: b.edgeId }] }, { objects: [a, b, { ...c, id: 'part' }] },
    { objects: [a], maxDepth: 0, objectCount: 1, linkCount: 0 }]) {
    expect(validCascadePlan({ ...plan, ...change }, root)).toBe(false)
  }
  const objects = [a, ...Array.from({ length: 50 }, (_, i) => ({ ...b, id: String(i), edgeId: String(i) }))]
  expect(validCascadePlan({ ...plan, objects, maxDepth: 1, objectCount: 51, linkCount: 50 }, root)).toBe(false)
  expect(validCascadePlan({ ...plan, objects: objects.slice(0, 50), maxDepth: 1, objectCount: 50, linkCount: 49 }, root)).toBe(true)
})

it.each([[false, false], [true, true]])('无删除权限或外部映射不展示级联入口 %s %s', async (allowed, mapped) => {
  const { props, api } = fixture(allowed, mapped)
  render(<InstanceDialog {...props} />)
  await screen.findByText('private-title')
  expect(screen.queryByText('预览级联删除')).toBeNull()
  expect(api.previewCascadeDelete).not.toHaveBeenCalled()
})

it('取消预览不写入，普通删除仍仅调用原接口', async () => {
  const { props, api } = fixture()
  render(<InstanceDialog {...props} />)
  await open()
  await screen.findByRole('list', { name: '级联删除范围' })
  expect(api.previewCascadeDelete).toHaveBeenCalledWith('notes', 'root', 'original', expect.any(AbortSignal))
  expect(document.body.textContent).not.toMatch(/private-title|secret-confirmation/)
  expect(screen.getByText(/深度 2 · 上级 #2/)).toBeTruthy()
  expect(button('确认级联删除').matches(':disabled')).toBe(true)
  fireEvent.click(button('取消删除'))
  fireEvent.click(button('删除实例'))
  fireEvent.click(button('确认删除'))
  await waitFor(() => expect(api.deleteInstance).toHaveBeenCalledWith('notes', 'root', 'original'))
  expect(api.cascadeDelete).not.toHaveBeenCalled()
})

it('明确勾选并确认后才执行，重放成功仅标记一次删除', async () => {
  const { api, props } = fixture()
  api.cascadeDelete.mockResolvedValueOnce({ ...result, replayed: true })
  render(<InstanceDialog {...props} />)
  await open()
  await confirm()
  await screen.findByText(/已核对原回执/)
  expect(props.onChanged).toHaveBeenCalledTimes(1)
  expect(api.cascadeDelete).toHaveBeenCalledWith('notes', 'root', 'original', { idempotencyKey: expect.any(String), confirmation: 'secret-confirmation' })
  expect(api.cascadeDeleteStatus).not.toHaveBeenCalled()
  expect(api.deleteInstance).not.toHaveBeenCalled()
  expect(screen.queryByText('private-title')).toBeNull()
})

it('确认过期后即使计时器尚未触发也不能提交，重新预览须重新确认', async () => {
  const { api, props } = fixture()
  const now = Date.now()
  render(<InstanceDialog {...props} />)
  await open()
  fireEvent.click(await screen.findByRole('checkbox'))
  const clock = vi.spyOn(Date, 'now').mockReturnValue(now + 301000)
  fireEvent.click(button('确认级联删除'))
  clock.mockRestore()
  expect(screen.getByText(/确认已过期/)).toBeTruthy()
  expect(api.cascadeDelete).not.toHaveBeenCalled()
  fireEvent.click(button('重新预览'))
  await screen.findByRole('checkbox')
  expect(button('确认级联删除').matches(':disabled')).toBe(true)
})

it.each([403, 409, 412, 422])('预览被拒绝 %s 时不显示服务原文或开放执行', async status => {
  const { api, props } = fixture()
  api.previewCascadeDelete.mockRejectedValueOnce(new ApiError(status, 'rejected', 'secret-confirmation'))
  render(<InstanceDialog {...props} />)
  await open()
  await screen.findByRole('alert')
  expect(document.body.textContent).not.toContain('secret-confirmation')
  expect(screen.queryByText('确认级联删除')).toBeNull()
  expect(api.cascadeDelete).not.toHaveBeenCalled()
  if (status === 403) expect(props.onForbidden).toHaveBeenCalled()
})

it('计划变化时清除旧确认，不自动预览或重试', async () => {
  const { api, props } = fixture()
  api.cascadeDelete.mockRejectedValueOnce(new ApiError(409, 'changed', 'private-title'))
  render(<InstanceDialog {...props} />)
  await open()
  await confirm()
  await screen.findByText(/计划发生变化/)
  expect(screen.queryByRole('checkbox')).toBeNull()
  expect(api.previewCascadeDelete).toHaveBeenCalledTimes(1)
  expect(api.cascadeDeleteStatus).not.toHaveBeenCalled()
  expect(props.onChanged).not.toHaveBeenCalled()
})

it('网络中断后只手动查验，未找到与查验中断保留原请求，过期后仍可核对', async () => {
  const { api, props } = fixture()
  api.cascadeDelete.mockRejectedValueOnce(new ApiError(0, 'network_error', 'private-title'))
  api.cascadeDeleteStatus.mockResolvedValueOnce({ status: 'not_found', committed: false, objectCount: 999 })
    .mockRejectedValueOnce(new ApiError(503, 'network_error', 'secret-confirmation'))
  const view = render(<InstanceDialog {...props} />)
  await open()
  await confirm()
  await screen.findByText(/删除结果尚未确认/)
  expect(api.cascadeDeleteStatus).not.toHaveBeenCalled()
  expect(screen.queryByText('确认级联删除')).toBeNull()
  fireEvent.click(button('查验回执'))
  await screen.findByText(/暂未找到回执/)
  expect(document.body.textContent).not.toMatch(/999|secret-confirmation|private-title/)
  fireEvent.click(button('查验回执'))
  await screen.findByText(/回执查验未成功/)
  view.unmount()
  const next = render(<CascadeReceipts api={fixture().props.api} />)
  expect(screen.queryByText('查验级联删除回执')).toBeNull()
  next.unmount()
  render(<CascadeReceipts api={props.api} />)
  fireEvent.click(button('查验级联删除回执'))
  const clock = vi.spyOn(Date, 'now').mockReturnValue(Date.now() + 360000)
  fireEvent.click(button('查验回执'))
  clock.mockRestore()
  await screen.findByText(/级联删除已提交/)
  expect(screen.queryByText('查验级联删除回执')).toBeNull()
  expect(api.cascadeDelete).toHaveBeenCalledTimes(1)
  expect(api.cascadeDeleteStatus.mock.calls).toEqual(Array(3).fill(api.cascadeDelete.mock.calls[0]))
})

it('提交数量与预览不一致时只查验，失败回执不显示数量或原始错误', async () => {
  const { api, props } = fixture()
  api.cascadeDelete.mockResolvedValueOnce({ ...result, objectCount: 99 })
  api.cascadeDeleteStatus.mockResolvedValueOnce({ status: 'failed', committed: false, objectCount: 99, error: { message: 'secret-confirmation' } })
  render(<InstanceDialog {...props} />)
  await open()
  await confirm()
  fireEvent.click(await screen.findByText('查验回执'))
  await screen.findByText(/级联删除失败，未提交/)
  expect(document.body.textContent).not.toMatch(/99|secret-confirmation/)
  expect(props.onChanged).not.toHaveBeenCalled()
  expect(api.cascadeDelete).toHaveBeenCalledTimes(1)
})

it('未决请求重开时即使根已删除也不重新读取，仍使用最初的强凭证', async () => {
  const { api, props } = fixture()
  api.cascadeDelete.mockRejectedValueOnce(new ApiError(502, 'invalid_response', 'unknown'))
  const view = render(<InstanceDialog {...props} />)
  await open()
  await confirm()
  await screen.findByText(/删除结果尚未确认/)
  view.unmount()
  api.getInstance.mockRejectedValue(new ApiError(404, 'not_found', 'gone'))
  render(<InstanceDialog {...props} />)
  fireEvent.click(button('查验回执'))
  await screen.findByText(/级联删除已提交/)
  expect(api.getInstance).toHaveBeenCalledTimes(1)
  expect(api.cascadeDeleteStatus.mock.calls[0]).toEqual(api.cascadeDelete.mock.calls[0])
  expect(api.previewCascadeDelete).toHaveBeenCalledTimes(1)
})
