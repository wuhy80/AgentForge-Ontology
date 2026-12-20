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
function batchPreview(size = 52): CascadeDeletePreview {
  const [first, part] = preview().objects
  return { ...preview(), objectCount: size, linkCount: size - 1, maxDepth: 1, confirmation: 'batch-only',
    batchObjectCount: size - 50, batchLinkCount: size - 50,
    objects: [first, ...Array.from({ length: size - 1 }, (_, i) => ({ ...part, id: `part-${i + 1}`, edgeId: `edge-${i + 1}` }))] }
}
const batchResult = { ...result, objectCount: 2, linkCount: 2, remainingObjectCount: 50 }
const budget = new ApiError(422, 'cascade_budget', 'private-title')
function fixture(allowed = true, mapped = false) {
  const api = {
    getInstance: vi.fn().mockResolvedValue(root),
    writeCapabilities: vi.fn().mockResolvedValue({ schemaId: 'notes', operations: [{ name: 'delete', allowed, writeFields: [] }] }),
    previewCascadeDelete: vi.fn().mockResolvedValue(preview()),
    cascadeDelete: vi.fn().mockResolvedValue(result),
    cascadeDeleteStatus: vi.fn().mockResolvedValue(result),
    previewCascadeDeleteBatch: vi.fn().mockResolvedValue(batchPreview()),
    cascadeDeleteBatch: vi.fn().mockResolvedValue(batchResult),
    cascadeDeleteBatchStatus: vi.fn().mockResolvedValue(batchResult),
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
  expect(screen.queryByText('预览分批删除')).toBeNull()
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

it('分批只接受 51 至 100 个对象的完整广度优先树，数量和模式须一致', () => {
  for (const n of [50, 51, 100, 101]) {
    const plan = batchPreview(n)
    expect(validCascadePlan(plan, root, true)).toBe(n === 51 || n === 100)
    expect(validCascadePlan(plan, root)).toBe(false)
  }
  const plan = batchPreview()
  for (const change of [{ batchObjectCount: undefined }, { batchLinkCount: undefined }, { batchObjectCount: 1 },
    { batchLinkCount: 3 }, { linkCount: 50 }, { objects: plan.objects.slice(0, 50) }]) {
    expect(validCascadePlan({ ...plan, ...change }, root, true)).toBe(false)
  }
  plan.maxDepth = 2
  plan.objects[50] = { ...plan.objects[50], parentSchemaId: 'parts', parentId: 'part-1', depth: 2 }
  plan.objects[51] = { ...plan.objects[51], parentSchemaId: 'parts', parentId: 'part-2', depth: 2 }
  expect(validCascadePlan(plan, root, true)).toBe(true)
  plan.objects.splice(50, 2, plan.objects[51], plan.objects[50])
  expect(validCascadePlan(plan, root, true)).toBe(false)
})

async function openBatch(api: ReturnType<typeof fixture>['api']) {
  api.previewCascadeDelete.mockRejectedValueOnce(budget)
  await open()
  const offer = await screen.findByRole('button', { name: '预览分批删除' })
  expect(api.previewCascadeDeleteBatch).not.toHaveBeenCalled()
  expect(screen.queryByRole('checkbox')).toBeNull()
  fireEvent.click(offer)
}
async function confirmBatch() {
  fireEvent.click(await screen.findByRole('checkbox', { name: /仅删除末尾 2 个部件及其 2 条入边，保留根对象/ }))
  fireEvent.click(button('确认删除本批'))
}

it('分批超限或返回原子计划时不提供确认，也不自动改用其他接口', async () => {
  const { api, props } = fixture()
  api.previewCascadeDeleteBatch.mockRejectedValueOnce(budget).mockResolvedValueOnce(preview())
  render(<InstanceDialog {...props} />)
  await openBatch(api)
  await screen.findByText(/分批删除仅支持/)
  expect(screen.queryByText('预览分批删除')).toBeNull()
  fireEvent.click(button('重新预览'))
  await screen.findByText(/预览范围不完整/)
  expect(screen.queryByRole('checkbox')).toBeNull()
  expect(api.previewCascadeDelete).toHaveBeenCalledTimes(1)
  expect(api.previewCascadeDeleteBatch).toHaveBeenCalledTimes(2)
  expect(api.cascadeDeleteBatch).not.toHaveBeenCalled()
})

it('本批只确认末尾对象和入边，提交后提示重新打开根，不标记根已删除或自动续删', async () => {
  const { api, props } = fixture()
  const view = render(<InstanceDialog {...props} />)
  await openBatch(api)
  await screen.findByText(/整棵树共 52 个对象、51 条关系/)
  expect(api.previewCascadeDeleteBatch).toHaveBeenCalledWith('notes', 'root', 'original', expect.any(AbortSignal))
  expect(screen.getByText(/保留 · #1 根对象/)).toBeTruthy()
  expect(screen.getAllByText(/^保留 ·/)).toHaveLength(50)
  expect(screen.getAllByText(/^本批删除 ·/)).toHaveLength(2)
  expect(button('确认删除本批').matches(':disabled')).toBe(true)
  expect(document.body.textContent).not.toMatch(/batch-only|secret-confirmation|private-title/)
  await confirmBatch()
  await screen.findByText(/本批删除 2 个对象、2 条关系。提交时保留 50 个对象.*重新打开根对象/)
  expect(screen.queryByText(/实例已删除/)).toBeNull()
  expect(screen.queryByRole('checkbox')).toBeNull()
  expect(api.cascadeDeleteBatch).toHaveBeenCalledWith('notes', 'root', 'original', { idempotencyKey: expect.any(String), confirmation: 'batch-only' })
  expect(props.onChanged).toHaveBeenCalledTimes(1)
  fireEvent.click(button('关闭'))
  expect(props.onClose).toHaveBeenCalledTimes(1)
  view.unmount()
  render(<InstanceDialog {...props} />)
  await open()
  await screen.findByRole('checkbox', { name: /同时删除根对象/ })
  expect(button('确认级联删除').matches(':disabled')).toBe(true)
  expect(api.getInstance).toHaveBeenCalledTimes(2)
  expect(api.previewCascadeDelete).toHaveBeenCalledTimes(2)
  expect(api.previewCascadeDeleteBatch).toHaveBeenCalledTimes(1)
  expect(api.cascadeDeleteBatch).toHaveBeenCalledTimes(1)
  expect(api.cascadeDelete).not.toHaveBeenCalled()
})

it('分批执行或查验缺少保留数、数量错用整树时保持未决，仅原会话可手动查验本批原文', async () => {
  const { api, props } = fixture()
  api.cascadeDeleteBatch.mockResolvedValueOnce({ ...batchResult, remainingObjectCount: undefined })
  api.cascadeDeleteBatchStatus.mockResolvedValueOnce({ ...batchResult, remainingObjectCount: 49 })
    .mockResolvedValueOnce({ ...batchResult, objectCount: 52, linkCount: 51 })
    .mockResolvedValueOnce({ ...batchResult, replayed: true })
  const view = render(<InstanceDialog {...props} />)
  await openBatch(api)
  await confirmBatch()
  await screen.findByText(/删除结果尚未确认/)
  expect(api.cascadeDeleteBatchStatus).not.toHaveBeenCalled()
  expect(screen.getByText(/刷新或中断后/)).toBeTruthy()
  view.unmount()
  const other = render(<CascadeReceipts api={fixture().props.api} />)
  expect(screen.queryByText('查验分批删除回执')).toBeNull()
  other.unmount()
  render(<InstanceDialog {...props} />)
  expect(api.getInstance).toHaveBeenCalledTimes(1)
  for (let i = 0; i < 2; i++) {
    fireEvent.click(button('查验回执'))
    await screen.findByText(/回执查验未成功/)
    expect(props.onChanged).not.toHaveBeenCalled()
  }
  fireEvent.click(button('查验回执'))
  await screen.findByText(/分批删除已提交.*已核对原回执/)
  expect(api.cascadeDeleteBatchStatus.mock.calls).toEqual(Array(3).fill(api.cascadeDeleteBatch.mock.calls[0]))
  expect(api.cascadeDeleteBatch).toHaveBeenCalledTimes(1)
  expect(api.cascadeDeleteStatus).not.toHaveBeenCalled()
  expect(api.cascadeDelete).not.toHaveBeenCalled()
})
