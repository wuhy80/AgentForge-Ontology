import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import type { ApiClient } from '../../lib/api'
import { ApiError } from '../../lib/api'
import type { DefinitionRecord, QueryResult, SchemaLink } from '../../lib/types'
import { RelatedInstances } from './RelatedInstances'

afterEach(cleanup)

const schema: DefinitionRecord = { status: 'active', etag: 'schema-current', definition: {
  id: 'notes', tenantId: 'tenant', categoryId: 'knowledge', groupId: 'group', kind: 'schema', name: '笔记',
  schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: 'title', name: '标题', dataType: 'string' }] },
} }
const target: DefinitionRecord = { ...schema, definition: { ...schema.definition, id: 'tags', name: '标签', schema: { ...schema.definition.schema!, properties: [{ id: 'label', name: '标签名称', dataType: 'string' }] } } }
const link: DefinitionRecord = { status: 'active', etag: 'link-current', definition: {
  ...schema.definition, id: 'note-tags', kind: 'link', name: '笔记标记标签', schema: undefined,
  link: { sourceSchemaId: 'notes', targetSchemaId: 'tags', forwardName: '标记标签', reverseName: '标记笔记', cardinality: 'N:M', onDelete: 'restrict', storageBinding: { mode: 'managed' } },
} }
const out: SchemaLink = { linkRef: { id: 'note-tags' }, direction: 'out', name: '标记标签', sourceSchemaId: 'notes', targetSchemaId: 'tags', cardinality: 'N:M' }
const result: QueryResult = { fields: target.definition.schema!.properties, data: [{ id: 'tag-1', schemaId: 'tags', etag: 'tag-current', values: { label: '知识图谱' } }], hasMore: true, nextCursor: 'related-cursor' }
function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((yes) => { resolve = yes })
  return { promise, resolve }
}
function fixture(navigation = out, currentLink = link) {
  const api = {
    linkWriteCapabilities: vi.fn().mockResolvedValue({
      linkId: 'note-tags', canQuery: true, canCreate: true, canDelete: true,
      temporal: !!currentLink.definition.link?.temporal,
      readableFields: currentLink.definition.link?.properties?.map(p => p.id) ?? [],
      writableFields: currentLink.definition.link?.properties?.map(p => p.id) ?? [],
      editableFields: currentLink.definition.link?.properties?.map(p => p.id) ?? [],
    }),
    schemaLinks: vi.fn().mockResolvedValue([navigation]),
    getCurrent: vi.fn().mockImplementation(async (id) => id === 'note-tags' ? currentLink : id === 'notes' ? schema : target),
    query: vi.fn().mockResolvedValue(result),
    linkOrder: vi.fn(),
    changeLinkOrder: vi.fn(),
    listLinkInstances: vi.fn().mockResolvedValue({ data: [{ id: 'edge-1', linkId: 'note-tags', sourceId: 'note-1', targetId: 'tag-1', etag: 'edge-current' }], hasMore: true, nextCursor: 'edges-cursor' }),
    createLinkInstance: vi.fn().mockResolvedValue({ id: 'new-edge', etag: 'new-current' }),
    replaceLinkValues: vi.fn(),
    updateLinkValidity: vi.fn(),
    deleteLinkInstance: vi.fn().mockResolvedValue(undefined),
  }
  const props = { api: api as unknown as ApiClient, schema, instanceId: 'note-1', onClose: vi.fn(), onForbidden: vi.fn() }
  return { api, props }
}

it.each(['out', 'in'] as const)('强制归属目录 %s 说明角色并阻止单独解除，保留查询能力', async direction => {
  const navigation: SchemaLink = { ...out, composition: true, requiredOwner: true, direction,
    ...(direction === 'in' ? { sourceSchemaId: 'tags', targetSchemaId: 'notes', name: '所属笔记' } : {}), cardinality: direction === 'in' ? 'N:1' : '1:N' }
  const { api, props } = fixture(navigation, { ...link, definition: { ...link.definition,
    link: { ...link.definition.link!, cardinality: '1:N', composition: true, requiredOwner: true } } })
  render(<RelatedInstances {...props} schema={direction === 'in' ? target : schema} instanceId={direction === 'in' ? 'tag-1' : 'note-1'} />)
  expect(await screen.findByRole('option', { name: /强制归属/ })).toBeTruthy()
  expect(await screen.findByText(direction === 'in' ? /当前对象是部件。每个部件必须/ : /当前对象是整体。每个部件必须/)).toBeTruthy()
  fireEvent.click(screen.getByRole('button', { name: '维护对象关系' }))
  await waitFor(() => expect(screen.getByText('读取已有关系').matches(':disabled')).toBe(false))
  fireEvent.click(screen.getByText('读取已有关系'))
  const remove = await screen.findByRole('button', { name: '移除关系' })
  expect(remove.matches(':disabled')).toBe(true)
  fireEvent.click(remove)
  expect(screen.queryByText('确认移除关系')).toBeNull()
  expect(api.deleteLinkInstance).not.toHaveBeenCalled()
})

it('时间型事实范围与有效期更正保留微秒、原边和强凭证，冲突后重新读取', async () => {
  const temporal = { ...link, definition: { ...link.definition, link: { ...link.definition.link!, temporal: true } } }
  const { api, props } = fixture({ ...out, temporal: true }, temporal)
  const edge = { id: 'edge-1', linkId: 'note-tags', sourceId: 'note-1', targetId: 'tag-1', etag: 'edge-v1', validFrom: '2026-12-01T00:00:00.123456Z' }
  api.listLinkInstances.mockResolvedValue({ data: [edge], asOf: '2026-12-13T00:00:00.000000Z', hasMore: true, nextCursor: 'next' })
  api.updateLinkValidity.mockRejectedValueOnce(new ApiError(412, 'conflict', '关系已改变'))
  render(<RelatedInstances {...props} />)
  fireEvent.click(await screen.findByRole('button', { name: '维护对象关系' }))
  await waitFor(() => expect((screen.getByText('读取已有关系') as HTMLButtonElement).disabled).toBe(false))
  fireEvent.change(screen.getByLabelText('关系事实范围'), { target: { value: 'all' } })
  fireEvent.click(screen.getByText('读取已有关系'))
  fireEvent.click(await screen.findByText('编辑有效期'))
  fireEvent.change(screen.getByLabelText('失效时间（可空）'), { target: { value: '2026-12-14T08:00:00.654321+08:00' } })
  fireEvent.click(screen.getByText('保存有效期'))
  await screen.findByText('请重新读取已有关系核对有效期，再继续操作。')
  expect(api.listLinkInstances.mock.calls[0][6]).toEqual({ allIntervals: true })
  expect(api.updateLinkValidity.mock.calls[0]).toEqual([{ ...edge, validTo: '2026-12-14T08:00:00.654321+08:00' }, { validFrom: edge.validFrom, validTo: '2026-12-14T00:00:00.654321Z' }])
  expect(screen.queryByText('编辑有效期')).toBeNull()
  fireEvent.change(screen.getByLabelText('关系事实范围'), { target: { value: 'asOf' } })
  fireEvent.change(screen.getByLabelText('事实查询时点'), { target: { value: '2026-12-13T08:00:00+08:00' } })
  fireEvent.click(screen.getByText('读取已有关系'))
  await screen.findByText('编辑有效期')
  expect(api.listLinkInstances.mock.calls[1][6]).toEqual({ asOf: '2026-12-13T00:00:00.000000Z' })
  fireEvent.click(screen.getByText('更多已有关系'))
  await waitFor(() => expect(api.listLinkInstances).toHaveBeenCalledTimes(3))
  expect(api.listLinkInstances.mock.calls[2][3]).toBe('next')
  expect(api.listLinkInstances.mock.calls[2][6]).toEqual(api.listLinkInstances.mock.calls[1][6])
})

describe('真实关联数据界面', () => {
  it('按 Link 和方向查询，条件及投影作用于返回对象，续页复用已执行的关系查询', async () => {
    const { api, props } = fixture()
    render(<RelatedInstances {...props} />)
    fireEvent.click(await screen.findByRole('checkbox', { name: '关联字段：标签名称' }))
    fireEvent.change(screen.getByLabelText('关联筛选属性'), { target: { value: 'label' } })
    fireEvent.change(screen.getByLabelText('比较值'), { target: { value: '知识图谱' } })
    fireEvent.click(screen.getByRole('button', { name: '查询关联对象' }))
    await within(await screen.findByRole('region', { name: '关联查询结果' })).findByText('知识图谱')
    expect(api.query.mock.calls[0][0]).toEqual({ from: { schemaId: 'tags' }, via: { linkId: 'note-tags', direction: 'out', instanceId: 'note-1' }, select: ['label'], where: { op: 'and', args: [{ op: 'eq', field: 'label', value: '知识图谱' }] }, page: { limit: 25 } })
    fireEvent.click(screen.getByRole('button', { name: '关联下一页' }))
    await waitFor(() => expect(api.query).toHaveBeenCalledTimes(2))
    expect(api.query.mock.calls[1][0]).toEqual({ ...api.query.mock.calls[0][0], page: { limit: 25, cursor: 'related-cursor' } })
    fireEvent.change(screen.getByLabelText('关联每页条数'), { target: { value: '10' } })
    expect((screen.getByRole('button', { name: '关联下一页' }) as HTMLButtonElement).disabled).toBe(true)
  })

  it('取消请求并忽略迟到结果，授权拒绝清空已经读取的数据', async () => {
    const { api, props } = fixture()
    const pending = deferred<QueryResult>()
    api.query.mockReturnValueOnce(pending.promise).mockResolvedValueOnce(result).mockRejectedValueOnce(new ApiError(403, 'forbidden', '关系查询无权限'))
    render(<RelatedInstances {...props} />)
    fireEvent.click(await screen.findByRole('checkbox', { name: '关联字段：标签名称' }))
    fireEvent.click(screen.getByRole('button', { name: '查询关联对象' }))
    const signal = api.query.mock.calls[0][1] as AbortSignal
    fireEvent.click(screen.getByRole('button', { name: '取消关联查询' }))
    expect(signal.aborted).toBe(true)
    await act(async () => pending.resolve(result))
    expect(screen.queryByText('知识图谱')).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: '查询关联对象' }))
    await screen.findByText('知识图谱')
    fireEvent.click(screen.getByRole('button', { name: '关联下一页' }))
    await screen.findByText('关系查询无权限')
    expect(props.onForbidden).toHaveBeenCalledWith(expect.stringContaining('用户与权限'))
    expect(screen.queryByText('知识图谱')).toBeNull()
  })

  it('未连接关系数据时说明缺少映射，并提供配置入口', async () => {
    const unbound = { ...link, definition: { ...link.definition, link: { ...link.definition.link!, storageBinding: undefined } } }
    const { api, props } = fixture(out, unbound)
    render(<RelatedInstances {...props} />)
    await screen.findByText('此关系尚未连接关系数据')
    expect(screen.getByRole('link', { name: '配置“笔记标记标签”' }).getAttribute('href')).toBe('#models/note-tags')
    expect(screen.queryByRole('button', { name: '查询关联对象' })).toBeNull()
    expect(api.query).not.toHaveBeenCalled()
  })

  it('反向添加仍保存原始source/target方向，移除使用边的ETag，并提供边列表续页', async () => {
    const reverse: SchemaLink = { ...out, direction: 'in', name: '标记笔记', sourceSchemaId: 'tags', targetSchemaId: 'notes' }
    const { api, props } = fixture(reverse)
    api.query.mockResolvedValue({ ...result, fields: schema.definition.schema!.properties, data: [{ id: 'note-1', schemaId: 'notes', etag: 'note-current', values: { title: '关系数据库建模' } }] })
    render(<RelatedInstances {...props} schema={target} instanceId="tag-1" />)
    fireEvent.click(await screen.findByRole('checkbox', { name: '关联字段：标题' }))
    fireEvent.click(screen.getByRole('button', { name: '维护对象关系' }))
    await waitFor(() => expect((screen.getByRole('button', { name: '读取可关联对象' }) as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByRole('button', { name: '读取可关联对象' }))
    await screen.findByLabelText('选择要关联的对象')
    expect(api.query.mock.calls[0][0]).toEqual({ from: { schemaId: 'notes' }, select: ['title'], page: { limit: 25 } })
    fireEvent.change(screen.getByLabelText('选择要关联的对象'), { target: { value: 'note-1' } })
    fireEvent.click(screen.getByRole('button', { name: '添加关系' }))
    await waitFor(() => expect(api.createLinkInstance).toHaveBeenCalledWith('note-tags', 'note-1', 'tag-1'))
    await waitFor(() => expect((screen.getByRole('button', { name: '读取已有关系' }) as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByRole('button', { name: '读取已有关系' }))
    await screen.findByRole('table', { name: '已有关系' })
    expect(api.listLinkInstances.mock.calls[0].slice(0, 4)).toEqual(['note-tags', 'in', 'tag-1', undefined])
    fireEvent.click(screen.getByRole('button', { name: '更多已有关系' }))
    await waitFor(() => expect(api.listLinkInstances).toHaveBeenCalledTimes(2))
    expect(api.listLinkInstances.mock.calls[1][3]).toBe('edges-cursor')
    fireEvent.click(screen.getByRole('button', { name: '移除关系' }))
    expect(api.deleteLinkInstance).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: '确认移除关系' }))
    await waitFor(() => expect(api.deleteLinkInstance).toHaveBeenCalledWith('note-tags', 'edge-1', 'edge-current'))
  })

  it('外部数据库映射只开放关联查询，不能维护关系事实', async () => {
    const mapped = { ...link, definition: { ...link.definition, link: { ...link.definition.link!, storageBinding: { mode: 'junction' as const, dataSourceId: 'source', table: 'note_tags', sourceColumn: 'note_id', targetColumn: 'tag_id' } } } }
    const { props } = fixture(out, mapped)
    render(<RelatedInstances {...props} />)
    await screen.findByText('已有数据库映射 · 只读关系')
    expect(screen.queryByRole('button', { name: '维护对象关系' })).toBeNull()
  })

  it('写入未确认前禁用收起、关闭、切换关系及查询，成功后使旧关联结果失效', async () => {
    const { api, props } = fixture()
    const pending = deferred<{ id: string; etag: string }>()
    api.createLinkInstance.mockReturnValueOnce(pending.promise)
    render(<RelatedInstances {...props} />)
    fireEvent.click(await screen.findByRole('checkbox', { name: '关联字段：标签名称' }))
    fireEvent.click(screen.getByRole('button', { name: '查询关联对象' }))
    await screen.findByText('知识图谱')
    fireEvent.click(screen.getByRole('button', { name: '维护对象关系' }))
    await waitFor(() => expect((screen.getByRole('button', { name: '读取可关联对象' }) as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByRole('button', { name: '读取可关联对象' }))
    await screen.findByLabelText('选择要关联的对象')
    fireEvent.change(screen.getByLabelText('选择要关联的对象'), { target: { value: 'tag-1' } })
    fireEvent.click(screen.getByRole('button', { name: '添加关系' }))
    expect((screen.getByRole('button', { name: '收起关系维护' }) as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByRole('button', { name: '关闭对话框' }) as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByRole('button', { name: '查询关联对象' }) as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByLabelText('查询关系') as HTMLSelectElement).disabled).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: '收起关系维护' }))
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(props.onClose).not.toHaveBeenCalled()
    await act(async () => pending.resolve({ id: 'new-edge', etag: 'new-current' }))
    await screen.findByText('关系已添加。请重新查询关联数据。')
    expect(screen.getByText('关联查询配置或数据已改变，请重新查询；续页已停用。')).toBeTruthy()
    expect((screen.getByRole('button', { name: '关联下一页' }) as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByRole('button', { name: '关闭对话框' }) as HTMLButtonElement).disabled).toBe(false)
  })
})

it('关系属性保留精确小数和否，清空使用新回执，冲突后丢弃失效边', async () => {
  const fields = [{ id: 'amount', name: '数量', dataType: 'decimal' }, { id: 'flag', name: '重点', dataType: 'boolean' }] as const
  const { api, props } = fixture(out, { ...link, definition: { ...link.definition, link: { ...link.definition.link!, properties: [...fields] } } })
  const edge = { id: 'edge-1', linkId: 'note-tags', sourceId: 'note-1', targetId: 'tag-1', etag: 'v1' }
  const values = { amount: '9007199254740993.0001', flag: false }
  api.listLinkInstances.mockResolvedValue({ data: [{ ...edge, values }], hasMore: false })
  api.replaceLinkValues.mockResolvedValueOnce({ ...edge, etag: 'v2' }).mockRejectedValueOnce(new ApiError(412, 'conflict', '已改变'))
  render(<RelatedInstances {...props} />)
  fireEvent.click(await screen.findByRole('button', { name: '维护对象关系' }))
  await waitFor(() => expect((screen.getByText('读取已有关系') as HTMLButtonElement).disabled).toBe(false))
  fireEvent.click(screen.getByText('读取已有关系'))
  fireEvent.click(await screen.findByText('编辑属性'))
  expect((screen.getByLabelText('数量') as HTMLInputElement).value).toBe(values.amount)
  expect((screen.getByLabelText('重点') as HTMLSelectElement).value).toBe('false')
  fireEvent.click(screen.getByText('清空属性'))
  fireEvent.click(screen.getByText('保存属性'))
  await waitFor(() => expect(screen.queryByText('保存属性')).toBeNull())
  expect(api.replaceLinkValues.mock.calls[0][1]).toEqual({})
  fireEvent.click(screen.getByText('编辑属性'))
  fireEvent.change(screen.getByLabelText('数量'), { target: { value: values.amount } })
  fireEvent.change(screen.getByLabelText('重点'), { target: { value: 'false' } })
  fireEvent.click(screen.getByText('保存属性'))
  await screen.findByText(/关系已改变，请重新读取/)
  expect(api.replaceLinkValues.mock.calls[1][0].etag).toBe('v2')
  expect(api.replaceLinkValues.mock.calls[1][1]).toEqual(values)
  expect(screen.queryByText('编辑属性')).toBeNull()
})

it('属性表单隐藏无权读取字段，清空时保留可读但只读的值', async () => {
  const propsList = [{ id: 'note', name: '备注', dataType: 'string' as const }, { id: 'cost', name: '成本', dataType: 'decimal' as const }, { id: 'flag', name: '审核', dataType: 'boolean' as const }]
  const { api, props } = fixture(out, { ...link, definition: { ...link.definition, link: { ...link.definition.link!, properties: propsList } } })
  api.linkWriteCapabilities.mockResolvedValue({ linkId: 'note-tags', canQuery: true, canCreate: true, canDelete: true,
    readableFields: ['note', 'flag'], writableFields: ['note'], editableFields: ['note'] })
  const edge = { id: 'edge-1', linkId: 'note-tags', sourceId: 'note-1', targetId: 'tag-1', etag: 'v1', values: { note: '原备注', flag: false } }
  api.listLinkInstances.mockResolvedValue({ data: [edge], readableFields: ['note', 'flag'], hasMore: false })
  api.replaceLinkValues.mockResolvedValue({ ...edge, values: { flag: false }, etag: 'v2' })
  render(<RelatedInstances {...props} />)
  fireEvent.click(await screen.findByRole('button', { name: '维护对象关系' }))
  await waitFor(() => expect((screen.getByText('读取已有关系') as HTMLButtonElement).disabled).toBe(false))
  await waitFor(() => expect((screen.getByText('读取已有关系') as HTMLButtonElement).disabled).toBe(false))
  fireEvent.click(screen.getByText('读取已有关系'))
  fireEvent.click(await screen.findByText('编辑属性'))
  expect(screen.queryByLabelText('成本')).toBeNull()
  expect((screen.getByLabelText('审核') as HTMLInputElement).disabled).toBe(true)
  fireEvent.click(screen.getByText('清空属性'))
  fireEvent.click(screen.getByText('保存属性'))
  await waitFor(() => expect(api.replaceLinkValues).toHaveBeenCalled())
  expect(api.replaceLinkValues.mock.calls[0][1]).toEqual({ flag: false })
})

it('部分可见的有序成员禁止重排，保留查看和读取能力', async () => {
  const { api, props } = fixture(out, { ...link, definition: { ...link.definition, link: { ...link.definition.link!, ordered: true } } })
  api.linkOrder.mockResolvedValue({ data: [{ id: 'first', sourceId: 'note-1', targetId: 'tag-1', etag: 'e', linkId: 'note-tags' }], etag: 'order', complete: false, hasMore: false })
  render(<RelatedInstances {...props} />)
  fireEvent.click(await screen.findByRole('button', { name: '维护对象关系' }))
  await waitFor(() => expect((screen.getByRole('button', { name: '读取已有关系' }) as HTMLButtonElement).disabled).toBe(false))
  fireEvent.click(screen.getByRole('button', { name: '读取已有关系' }))
  await screen.findByText(/当前成员不完全可见/)
  expect((screen.getByText('上移') as HTMLButtonElement).disabled).toBe(true)
  expect((screen.getByText('下移') as HTMLButtonElement).disabled).toBe(true)
  expect(api.changeLinkOrder).not.toHaveBeenCalled()
})
