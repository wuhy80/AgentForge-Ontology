import { describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { ApiError, type ApiClient } from '../../lib/api'
import type { DefinitionRecord, QueryResult } from '../../lib/types'
import { LinkDataPreview } from './LinkDataPreview'

const base = { tenantId: 'tenant', categoryId: 'knowledge', groupId: 'group' }
const schemas: DefinitionRecord[] = [
  { status: 'active', etag: 'notes-current', definition: { ...base, id: 'notes', kind: 'schema', name: '笔记', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: 'body', name: '正文', dataType: 'longtext' }, { id: 'title', name: '标题', dataType: 'string' }] } } },
  { status: 'active', etag: 'refs-current', definition: { ...base, id: 'refs', kind: 'schema', name: '引用记录', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: 'text', name: '引用内容', dataType: 'string' }] } } },
]
const current: DefinitionRecord = { status: 'active', etag: 'link-current', definition: { ...base, id: 'note-refs', kind: 'link', name: '笔记产生引用', link: { sourceSchemaId: 'notes', targetSchemaId: 'refs', forwardName: '产生引用', reverseName: '源自笔记', cardinality: '1:N', onDelete: 'restrict', storageBinding: { mode: 'foreign_key', dataSourceId: 'source', foreignKeySide: 'target', foreignKeyColumn: 'note_id' } } } }
const origin: QueryResult = { fields: [schemas[0].definition.schema!.properties[1]], data: [{ id: 'note-1', schemaId: 'notes', etag: 'row-current', values: { title: 'Ontology概念' } }], hasMore: false }
const related: QueryResult = { fields: schemas[1].definition.schema!.properties, data: [{ id: 'ref-1', schemaId: 'refs', etag: 'ref-current', values: { text: '关系建模' } }], hasMore: true, nextCursor: 'related-next' }
function fixture(query = vi.fn().mockResolvedValue(origin)) {
  const api = { query } as unknown as ApiClient
  return { query, api }
}
async function selectOrigin() {
  fireEvent.click(screen.getByRole('button', { name: '读取起点记录' }))
  await screen.findByRole('option', { name: /Ontology概念/ })
  fireEvent.change(screen.getByLabelText('起点记录'), { target: { value: 'note-1' } })
}

describe('关系当前态数据预览', () => {
  it('手动读取小页起点，默认避开longtext，再用当前Link执行带起点的正向查询与续页', async () => {
    const { api, query } = fixture(vi.fn().mockResolvedValueOnce(origin).mockResolvedValue(related))
    render(<LinkDataPreview api={api} current={current} schemas={schemas} draft />)
    expect(query).not.toHaveBeenCalled()
    expect(screen.getByText(/草稿尚未发布/)).toBeTruthy()
    expect(screen.getByText(/此外部关系只读/)).toBeTruthy()
    await selectOrigin()
    expect(query).toHaveBeenNthCalledWith(1, { from: { schemaId: 'notes' }, select: ['title'], page: { limit: 10 } }, expect.any(AbortSignal))
    fireEvent.click(screen.getByRole('button', { name: '查询关联记录' }))
    await screen.findByRole('cell', { name: '关系建模' })
    expect(screen.queryByRole('figure')).toBeNull()
    expect(query).toHaveBeenNthCalledWith(2, { from: { schemaId: 'refs' }, via: { linkId: 'note-refs', direction: 'out', instanceId: 'note-1' }, select: ['text'], page: { limit: 5 } }, expect.any(AbortSignal))
    fireEvent.click(screen.getByRole('button', { name: '关联下一页' }))
    await waitFor(() => expect(query).toHaveBeenCalledTimes(3))
    expect(query.mock.calls[2][0].page).toEqual({ limit: 5, cursor: 'related-next' })
  })

  it('切换方向清除起点和旧结果，反向起点来自目标对象', async () => {
    const refs: QueryResult = { ...related, hasMore: false }
    const { api, query } = fixture(vi.fn().mockResolvedValueOnce(origin).mockResolvedValueOnce(related).mockResolvedValueOnce(refs).mockResolvedValue(origin))
    render(<LinkDataPreview api={api} current={current} schemas={schemas} draft={false} />)
    await selectOrigin()
    fireEvent.click(screen.getByRole('button', { name: '查询关联记录' }))
    await screen.findByRole('table', { name: '关系数据预览' })
    fireEvent.change(screen.getByLabelText('查询方向'), { target: { value: 'in' } })
    expect(screen.queryByRole('table', { name: '关系数据预览' })).toBeNull()
    expect(screen.queryByLabelText('起点记录')).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: '读取起点记录' }))
    await screen.findByRole('option', { name: /关系建模/ })
    fireEvent.change(screen.getByLabelText('起点记录'), { target: { value: 'ref-1' } })
    fireEvent.click(screen.getByRole('button', { name: '查询关联记录' }))
    await waitFor(() => expect(query).toHaveBeenCalledTimes(4))
    expect(query.mock.calls[3][0]).toMatchObject({ from: { schemaId: 'notes' }, via: { linkId: 'note-refs', direction: 'in', instanceId: 'ref-1' }, select: ['title'] })
  })

  it('取消和切方向使迟到响应无效，端点目录撤权卸载并清除结果', async () => {
    let resolve!: (result: QueryResult) => void
    const delayed = new Promise<QueryResult>((done) => { resolve = done })
    const { api, query } = fixture(vi.fn().mockResolvedValueOnce(origin).mockReturnValueOnce(delayed).mockResolvedValue(origin))
    const view = render(<LinkDataPreview api={api} current={current} schemas={schemas} draft={false} />)
    await selectOrigin()
    fireEvent.click(screen.getByRole('button', { name: '查询关联记录' }))
    const signal = query.mock.calls[1][1] as AbortSignal
    fireEvent.click(screen.getByRole('button', { name: '取消读取' }))
    expect(signal.aborted).toBe(true)
    fireEvent.change(screen.getByLabelText('查询方向'), { target: { value: 'in' } })
    await act(async () => resolve(related))
    expect(screen.queryByRole('table', { name: '关系数据预览' })).toBeNull()
    view.rerender(<LinkDataPreview api={api} current={current} schemas={[schemas[0]]} draft={false} />)
    expect(screen.getByText(/端点的当前定义不可见/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: '读取起点记录' })).toBeNull()
  })

  it('403清理旧关联结果与起点，游标失效不沿用旧页', async () => {
    const { api, query } = fixture(vi.fn().mockResolvedValueOnce(origin).mockResolvedValueOnce(related).mockRejectedValueOnce(new ApiError(422, 'invalid_cursor', '关联内容已改变')).mockResolvedValueOnce(related).mockRejectedValueOnce(new ApiError(403, 'forbidden', '没有查询权限')))
    render(<LinkDataPreview api={api} current={current} schemas={schemas} draft={false} />)
    await selectOrigin()
    fireEvent.click(screen.getByRole('button', { name: '查询关联记录' }))
    await screen.findByRole('table', { name: '关系数据预览' })
    fireEvent.click(screen.getByRole('button', { name: '关联下一页' }))
    await screen.findByText(/旧游标已失效/)
    expect(screen.queryByRole('table', { name: '关系数据预览' })).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: '查询关联记录' }))
    await screen.findByRole('table', { name: '关系数据预览' })
    expect(query.mock.calls[3][0].page).toEqual({ limit: 5 })
    fireEvent.click(screen.getByRole('button', { name: '查询关联记录' }))
    await screen.findByRole('alert')
    expect(screen.queryByRole('table', { name: '关系数据预览' })).toBeNull()
    expect(screen.queryByLabelText('起点记录')).toBeNull()
  })

  it('未生效、未绑定或缺少当前端点时不访问业务数据', () => {
    const { api, query } = fixture()
    const view = render(<LinkDataPreview api={api} schemas={schemas} draft />)
    expect(screen.getByText(/尚未生效/)).toBeTruthy()
    view.rerender(<LinkDataPreview api={api} current={{ ...current, definition: { ...current.definition, link: { ...current.definition.link!, storageBinding: undefined } } }} schemas={schemas} draft />)
    expect(screen.getByText(/当前只有关系定义/)).toBeTruthy()
    view.rerender(<LinkDataPreview api={api} current={current} schemas={[{ ...schemas[0], definition: { ...schemas[0].definition, tenantId: 'other-tenant' } }, schemas[1]]} draft={false} />)
    expect(screen.getByText(/端点的当前定义不可见/)).toBeTruthy()
    expect(query).not.toHaveBeenCalled()
  })
})

describe('组合归属实例图', () => {
  const composition: DefinitionRecord = { ...current, definition: { ...current.definition,
    link: { ...current.definition.link!, composition: true, storageBinding: { mode: 'managed' } },
  } }
  const graph = () => screen.findByRole('figure', { name: '组合归属实例图' })
  const run = () => fireEvent.click(screen.getByRole('button', { name: '查询关联记录' }))
  const next = () => fireEvent.click(screen.getByRole('button', { name: '关联下一页' }))

  it('复用同一次 via 的可见投影，跨模型同 ID 不合并，续页替换节点且不回显标识', async () => {
    const first = { ...related, data: [
      { ...related.data[0], id: 'note-1', values: { text: '第一段', other: '未投影内容' } },
      { ...related.data[0], values: { text: null } },
    ] }
    const { api, query } = fixture(vi.fn().mockResolvedValueOnce(origin).mockResolvedValueOnce(first)
      .mockResolvedValueOnce({ ...related, hasMore: false, nextCursor: undefined }))
    render(<LinkDataPreview api={api} current={composition} schemas={schemas} draft />)
    await selectOrigin()
    expect(screen.queryByRole('figure')).toBeNull()
    expect(query).toHaveBeenCalledTimes(1)
    run()
    const figure = await graph()
    expect(figure.textContent).toContain('整体 · 笔记 · 已选')
    expect(figure.textContent).toContain('Ontology概念')
    expect(figure.textContent).toContain('直接部件 · 引用记录 · 第 1 行')
    expect(figure.textContent).toContain('第一段')
    expect(figure.textContent).toContain('未命名记录')
    expect(figure.textContent).toContain('还有下一页')
    expect(figure.innerHTML).not.toMatch(/note-1|ref-1|note-refs|未投影内容|related-next/)
    expect(query.mock.calls[1][0]).toEqual({ from: { schemaId: 'refs' }, via: { linkId: 'note-refs', direction: 'out', instanceId: 'note-1' }, select: ['text'], page: { limit: 5 } })
    next()
    await within(figure).findByText('关系建模')
    expect(figure.textContent).toContain('第 2 页')
    expect(figure.textContent).not.toMatch(/第一段|还有下一页/)
    expect(query).toHaveBeenCalledTimes(3)
    expect(query.mock.calls[2][0]).toEqual({ ...query.mock.calls[1][0], page: { limit: 5, cursor: 'related-next' } })
    fireEvent.click(screen.getByLabelText('关联返回字段：引用内容'))
    expect(screen.queryByRole('figure')).toBeNull()
  })

  it('同模型反向将整体放在已选部件之前，切方向、换起点和空页不保留旧节点', async () => {
    const same = { ...composition, definition: { ...composition.definition, link: { ...composition.definition.link!, targetSchemaId: 'notes' } } }
    const whole = { ...origin, data: [{ ...origin.data[0], id: 'parent', values: { title: '知识目录' } }] }
    const empty = { ...origin, data: [] }
    const { api, query } = fixture(vi.fn().mockResolvedValueOnce(origin).mockResolvedValueOnce(whole)
      .mockResolvedValueOnce(empty).mockResolvedValueOnce(origin).mockResolvedValueOnce(empty))
    render(<LinkDataPreview api={api} current={same} schemas={schemas} draft={false} />)
    fireEvent.change(screen.getByLabelText('查询方向'), { target: { value: 'in' } })
    await selectOrigin()
    run()
    const figure = await graph()
    expect(figure.textContent).toMatch(/整体 · 笔记 · 第 1 行知识目录直接部件 · 笔记 · 已选Ontology概念/)
    expect(query.mock.calls[1][0]).toEqual({ from: { schemaId: 'notes' }, via: { linkId: 'note-refs', direction: 'in', instanceId: 'note-1' }, select: ['title'], page: { limit: 5 } })
    fireEvent.change(screen.getByLabelText('起点记录'), { target: { value: '' } })
    expect(screen.queryByRole('figure')).toBeNull()
    fireEvent.change(screen.getByLabelText('起点记录'), { target: { value: 'note-1' } })
    run()
    await screen.findByText('此关系下没有可见的所属整体。')
    expect((await graph()).textContent).not.toContain('知识目录')
    fireEvent.change(screen.getByLabelText('查询方向'), { target: { value: 'out' } })
    expect(screen.queryByRole('figure')).toBeNull()
    await selectOrigin()
    run()
    await screen.findByText('此关系下没有可见的直接部件。')
    expect(query).toHaveBeenCalledTimes(5)
  })

  it('起点翻页清空图并等待重新选择，图与列表均不以 UUID 充当名称', async () => {
    const fields = [...origin.fields, { id: 'code', name: '编号', dataType: 'uuid' as const }]
    const notes = { ...schemas[0], definition: { ...schemas[0].definition, schema: { ...schemas[0].definition.schema!, properties: fields } } }
    const second = { ...origin, fields, data: [{ ...origin.data[0], id: 'second', values: { title: null, code: 'uuid-private' } }] }
    const { api, query } = fixture(vi.fn().mockResolvedValueOnce({ ...origin, fields, hasMore: true, nextCursor: 'starts-next' })
      .mockResolvedValueOnce(related).mockResolvedValueOnce(second).mockResolvedValueOnce(related))
    render(<LinkDataPreview api={api} current={composition} schemas={[notes, schemas[1]]} draft={false} />)
    await selectOrigin()
    run()
    await graph()
    fireEvent.click(screen.getByRole('button', { name: '起点下一页' }))
    await screen.findByRole('option', { name: '1. 未命名记录' })
    expect(query.mock.calls[2][0]).toEqual({ from: { schemaId: 'notes' }, select: ['title', 'code'], page: { limit: 10, cursor: 'starts-next' } })
    expect(screen.queryByRole('figure')).toBeNull()
    expect(query).toHaveBeenCalledTimes(3)
    fireEvent.change(screen.getByLabelText('起点记录'), { target: { value: 'second' } })
    run()
    expect((await graph()).textContent).not.toMatch(/uuid-private|Ontology概念/)
    expect(query.mock.calls[3][0].via.instanceId).toBe('second')
  })

  it.each<[number, string]>([[401, 'unauthenticated'], [403, 'forbidden'], [404, 'not_found'], [409, 'authorization_changed'], [422, 'invalid_cursor']])(
    '续页收到 %i 后清除图、起点和表格', async (status, code) => {
      const { api } = fixture(vi.fn().mockResolvedValueOnce(origin).mockResolvedValueOnce(related)
        .mockRejectedValueOnce(new ApiError(status, code, '请重新读取')))
      render(<LinkDataPreview api={api} current={composition} schemas={schemas} draft={false} />)
      await selectOrigin()
      run()
      await graph()
      next()
      await screen.findByRole('alert')
      expect(screen.queryByRole('figure')).toBeNull()
      expect(screen.queryByRole('table')).toBeNull()
      expect(screen.queryByLabelText('起点记录')).toBeNull()
    })

  it('端点不可见后丢弃在途续页，目录恢复不复用旧页', async () => {
    let resolve!: (page: QueryResult) => void
    const deferred = new Promise<QueryResult>(done => { resolve = done })
    const { api, query } = fixture(vi.fn().mockResolvedValueOnce(origin).mockResolvedValueOnce(related).mockReturnValueOnce(deferred))
    const preview = (items: DefinitionRecord[]) => <LinkDataPreview api={api} current={composition} schemas={items} draft={false} />
    const view = render(preview(schemas))
    await selectOrigin()
    run()
    await graph()
    next()
    view.rerender(preview([schemas[0]]))
    expect(query.mock.calls[2][1].aborted).toBe(true)
    view.rerender(preview(schemas))
    await act(async () => resolve(related))
    expect(screen.queryByRole('figure')).toBeNull()
    expect(screen.queryByLabelText('起点记录')).toBeNull()
  })

  it('即使定义未变，更换会话也清除已选记录、关联页和游标', async () => {
    const { api } = fixture(vi.fn().mockResolvedValueOnce(origin).mockResolvedValueOnce(related))
    const replacement = fixture()
    const view = render(<LinkDataPreview api={api} current={composition} schemas={schemas} draft={false} />)
    await selectOrigin()
    run()
    await graph()
    view.rerender(<LinkDataPreview api={replacement.api} current={composition} schemas={schemas} draft={false} />)
    expect(screen.queryByRole('figure')).toBeNull()
    expect(screen.queryByLabelText('起点记录')).toBeNull()
    expect(screen.queryByRole('button', { name: '关联下一页' })).toBeNull()
    expect(replacement.query).not.toHaveBeenCalled()
  })
})
