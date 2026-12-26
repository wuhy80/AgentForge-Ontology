import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { ApiError, type ApiClient } from '../../lib/api'
import type { Definition, DefinitionRecord } from '../../lib/types'
import type { ModelEditorProps } from './ModelEditor'
import { LinkVisualEditor } from './LinkVisualEditor'

vi.mock('./RelationGraph', () => ({ RelationGraph: ({ onConnect, links }: { onConnect?: (source: string, target: string) => void; links: DefinitionRecord[] }) => <div aria-label="关系画布测试替身"><output>{links[links.length - 1]?.definition.link?.forwardName}</output>{onConnect && <button onClick={() => onConnect('tags', 'notes')}>测试拖线</button>}</div> }))
const category = { id: 'knowledge', tenantId: 'tenant', name: '知识库' }
const base = { tenantId: 'tenant', categoryId: 'knowledge', groupId: 'group' }
const schemas: DefinitionRecord[] = ['notes', 'tags'].map((id) => ({ status: 'active', etag: id, definition: { ...base, id, kind: 'schema', name: id === 'notes' ? '笔记' : '标签', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: `${id}-name`, name: '名称', dataType: 'string' }] } } }))
const current: DefinitionRecord = { status: 'active', etag: 'current-link', definition: { ...base, id: 'link', kind: 'link', name: '笔记标记标签', link: { sourceSchemaId: 'notes', targetSchemaId: 'tags', forwardName: '标记标签', reverseName: '标记笔记', cardinality: 'N:M', onDelete: 'restrict' } } }
function fixture(initial: DefinitionRecord | undefined = current): { props: ModelEditorProps; api: Record<string, ReturnType<typeof vi.fn>> } {
  const api = {
    listGroups: vi.fn().mockResolvedValue([{ ...base, id: 'group', name: '知识组织' }]),
    createDefinition: vi.fn().mockImplementation(async (definition: Definition) => ({ definition: { ...definition, id: 'new-link', tenantId: 'tenant' }, status: 'draft', etag: 'created' })),
    saveDraft: vi.fn().mockImplementation(async (_id, definition: Definition) => ({ definition, status: 'draft', etag: 'draft-link' })),
    preview: vi.fn().mockResolvedValue({ status: 'ready', operationId: 'preview', statements: ['CREATE TABLE relation (...)'] }),
    publish: vi.fn().mockResolvedValue({ id: 'publication', tenantId: 'tenant', definitionId: 'link', status: 'succeeded' }),
    query: vi.fn().mockResolvedValue({ fields: [], data: [], hasMore: false }),
  }
  return { api, props: { api: api as unknown as ApiClient, categories: [category], categoryId: 'knowledge', entries: [...schemas, ...(initial ? [initial] : [])], currentEntries: [...schemas, current], initialKind: 'link', initialRecord: initial, onClose: vi.fn(), onOrganizations: vi.fn(), onSaved: vi.fn().mockResolvedValue(undefined), onPublished: vi.fn().mockResolvedValue(undefined), onPending: vi.fn() } }
}

describe('关系详情可视化编辑', () => {
  function composition(requiredOwner?: boolean): DefinitionRecord {
    return { ...current, definition: { ...current.definition, link: { ...current.definition.link!, cardinality: '1:N',
      composition: true, requiredOwner, storageBinding: { mode: 'managed' } } } }
  }
  const owner = () => screen.getByLabelText(/强制归属（部件/) as HTMLInputElement
  const mapping = () => fireEvent.click(screen.getByRole('tab', { name: '数据映射' }))

  function foreignKeyFixture(dataSourceId: string) {
    const record: DefinitionRecord = { ...current, definition: { ...current.definition, link: { ...current.definition.link!, cardinality: 'N:1',
      storageBinding: { mode: 'foreign_key', dataSourceId, foreignKeySide: 'source', foreignKeyColumn: 'tag_id' } } } }
    const { props, api } = fixture(record)
    const endpoints = schemas.map(({ definition, ...entry }): DefinitionRecord => ({ ...entry, definition: { ...definition,
      schema: { ...definition.schema!, mode: 'db_2_schema', storageBinding: { dataSourceId, table: definition.id, idColumn: 'id' } } } }))
    props.entries = props.currentEntries = [...endpoints, record]
    api.listDataSources = vi.fn()
    return { props, api }
  }

  it.each([
    { config: {}, suffix: '（只读）' },
    { config: { sqliteWritable: true }, suffix: '（来源未开启关系写入）' },
    { config: { sqliteWritable: true, sqliteLinkWrites: true }, suffix: '（来源已开启关系写入）' },
  ])('SQLite 外键顶栏和物理映射图同步显示来源配置 $suffix', async ({ config, suffix }) => {
    const { props, api } = foreignKeyFixture('sqlite:notes')
    api.listDataSources.mockResolvedValue([{ id: 'sqlite:notes', driver: 'sqlite', name: '笔记库', ...config }])
    render(<LinkVisualEditor {...props} />)
    expect(screen.getByText('SQLite 外键', { selector: '.model-editor-meta .badge' })).toBeTruthy()
    expect(api.listDataSources).not.toHaveBeenCalled()
    mapping()
    expect(screen.getByText('SQLite 外键映射', { selector: '.link-physical-canvas .badge' })).toBeTruthy()
    await screen.findByText(`SQLite 外键${suffix}`, { selector: '.model-editor-meta .badge' })
    expect(screen.getByText(`SQLite 外键映射${suffix}`, { selector: '.link-physical-canvas .badge' })).toBeTruthy()
    expect(screen.getByRole('option', { name: `映射对象表中的外键${suffix}`, selected: true })).toBeTruthy()
    expect(screen.queryByText(/外部只读/)).toBeNull()
    expect(api.listDataSources).toHaveBeenCalledTimes(1)
    expect(api.listDataSources).toHaveBeenCalledWith(expect.any(AbortSignal), true)
    fireEvent.click(screen.getByRole('tab', { name: '业务定义' }))
    expect(screen.getByText(`SQLite 外键${suffix}`, { selector: '.model-editor-meta .badge' })).toBeTruthy()
  })

  it('SQLite 来源重读失败时清除顶栏和物理映射图的旧写入提示', async () => {
    const { props, api } = foreignKeyFixture('sqlite:notes')
    api.listDataSources.mockResolvedValueOnce([{ id: 'sqlite:notes', driver: 'sqlite', sqliteWritable: true, sqliteLinkWrites: true }])
      .mockRejectedValueOnce(new Error('来源目录不可见'))
    render(<LinkVisualEditor {...props} />)
    mapping()
    await screen.findByText('SQLite 外键（来源已开启关系写入）')
    fireEvent.click(screen.getByRole('tab', { name: '业务定义' }))
    mapping()
    await screen.findByText('来源目录不可见')
    expect(screen.getByText('SQLite 外键', { selector: '.model-editor-meta .badge' })).toBeTruthy()
    expect(screen.getByText('SQLite 外键映射', { selector: '.link-physical-canvas .badge' })).toBeTruthy()
    expect(screen.getByRole('option', { name: '映射对象表中的外键', selected: true })).toBeTruthy()
    expect(screen.queryByText(/来源已开启关系写入|外部只读/)).toBeNull()
  })

  it('非 SQLite 外键仍显示外部只读，已生效映射不请求来源目录', async () => {
    const { props, api } = foreignKeyFixture('external')
    render(<LinkVisualEditor {...props} />)
    mapping()
    expect(screen.getByText('外部只读', { selector: '.model-editor-meta .badge' })).toBeTruthy()
    expect(screen.getByText('外部只读映射', { selector: '.link-physical-canvas .badge' })).toBeTruthy()
    expect(screen.getByRole('option', { name: '映射对象表中的外键（只读）', selected: true })).toBeTruthy()
    expect(api.listDataSources).not.toHaveBeenCalled()
  })

  it.each([true, false])('已发布组合不能通过不一致的草稿切换级联开关，原值 %s', async enabled => {
    const active = composition()
    active.definition.link!.cascadeDeleteParts = enabled
    const draft = composition()
    draft.definition.link!.cascadeDeleteParts = !enabled
    const { props, api } = fixture({ ...draft, status: 'draft', hasCurrent: true })
    render(<LinkVisualEditor {...props} currentEntries={[...schemas, active]} />)
    fireEvent.click(screen.getByRole('button', { name: '发布定义' }))
    expect(screen.getByText(/发布后不能更改/)).toBeTruthy()
    expect(api.publish).not.toHaveBeenCalled()
    expect(screen.getByLabelText('允许级联删除部件').matches(':disabled')).toBe(true)
  })

  it('生效组合改名保留级联开关，服务回显丢失时禁止发布', async () => {
    const active = composition(true)
    active.definition.link!.cascadeDeleteParts = true
    const { props, api } = fixture(active)
    api.saveDraft.mockResolvedValueOnce({ ...composition(true), status: 'draft' })
    render(<LinkVisualEditor {...props} currentEntries={[...schemas, active]} />)
    fireEvent.change(screen.getByLabelText('业务名称'), { target: { value: '改名' } })
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    await screen.findByText(/级联删除配置与提交内容不符/)
    expect(api.saveDraft.mock.calls[0][1].link).toEqual(active.definition.link)
    expect(screen.getByRole('button', { name: '发布定义' }).matches(':disabled')).toBe(true)
  })

  it('已有组合可开启强制归属，草稿可反悔，发布后立即锁定', async () => {
    const active = composition()
    const { props, api } = fixture(active)
    render(<LinkVisualEditor {...props} currentEntries={[...schemas, active]} />)
    mapping()
    expect(screen.getByLabelText(/组合归属（来源/).matches(':disabled')).toBe(true)
    expect(owner().checked).toBe(false)
    fireEvent.click(owner())
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    await screen.findByText(/草稿已保存。预览并发布/)
    expect(api.saveDraft.mock.calls[0][1].link).toEqual(composition(true).definition.link)
    fireEvent.click(owner())
    expect(owner().checked).toBe(false)
    fireEvent.click(owner())
    fireEvent.click(screen.getByRole('button', { name: '发布定义' }))
    await screen.findByText('发布成功，当前定义已生效。')
    expect(owner().checked && owner().disabled).toBe(true)
  })

  it('已有声明的草稿重开后改名保留强制归属，目录不可见时也不清除', async () => {
    const active = composition(true)
    const { props, api } = fixture({ ...active, status: 'draft', hasCurrent: true })
    const view = render(<LinkVisualEditor {...props} currentEntries={[...schemas, active]} />)
    mapping()
    expect(owner().checked && owner().disabled).toBe(true)
    view.rerender(<LinkVisualEditor {...props} currentEntries={[schemas[0]]} />)
    fireEvent.click(screen.getByRole('tab', { name: '业务定义' }))
    fireEvent.change(screen.getByLabelText('业务名称'), { target: { value: '改名' } })
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    await screen.findByText(/草稿已保存。预览并发布/)
    expect(api.saveDraft.mock.calls[0][1].link).toEqual(active.definition.link)
  })

  it('已有草稿缺少生效声明时禁止静默发布和保存', async () => {
    const { props, api } = fixture({ ...composition(), status: 'draft', hasCurrent: true })
    render(<LinkVisualEditor {...props} currentEntries={[...schemas, composition(true)]} />)
    fireEvent.click(screen.getByRole('button', { name: '发布定义' }))
    expect(screen.getByText(/不能通过编辑关闭，请重新勾选/)).toBeTruthy()
    expect(api.publish).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('tab', { name: '业务定义' }))
    fireEvent.change(screen.getByLabelText('业务名称'), { target: { value: '改名' } })
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    expect(api.saveDraft).not.toHaveBeenCalled()
    fireEvent.click(owner())
    expect(owner().checked && owner().disabled).toBe(true)
  })

  it.each([true, false])('服务回显丢失强制声明时保留本地内容并允许重读，新建 %s', async creating => {
    const active = composition()
    const { props, api } = fixture(active)
    if (creating) delete props.initialRecord
    const response = { ...active, status: 'draft' }
    api.saveDraft.mockResolvedValueOnce(response)
    api.createDefinition.mockResolvedValueOnce(response)
    api.getDraft = vi.fn().mockResolvedValue(response)
    render(<LinkVisualEditor {...props} currentEntries={creating ? schemas : [...schemas, active]}
      initialLink={{ sourceSchemaId: 'notes', targetSchemaId: 'tags' }} />)
    if (creating) {
      await screen.findByRole('option', { name: '知识组织' })
      fireEvent.change(screen.getByLabelText('分组'), { target: { value: 'group' } })
      fireEvent.change(screen.getByLabelText('业务名称'), { target: { value: '笔记包含标签' } })
      fireEvent.change(screen.getByLabelText('正向业务名称'), { target: { value: '包含标签' } })
      fireEvent.change(screen.getByLabelText('反向业务名称'), { target: { value: '所属笔记' } })
    }
    mapping()
    if (creating) {
      fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: 'managed' } })
      fireEvent.click(screen.getByLabelText(/组合归属（来源/))
    }
    fireEvent.click(owner())
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    await screen.findByText(/服务器返回的草稿缺少有效的强制归属声明/)
    expect(owner().checked).toBe(true)
    expect(screen.getByRole('button', { name: '发布定义' }).matches(':disabled')).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: '载入最新内容' }))
    fireEvent.click(screen.getByRole('button', { name: '确认载入' }))
    await screen.findByText('已载入服务器最新内容。')
    expect(api.getDraft).toHaveBeenCalledWith('link')
    expect(owner().checked).toBe(false)
    expect(api.publish).not.toHaveBeenCalled()
  })

  it.each(['拖线', '来源模型', '目标模型'])('组合关系限制基数，%s更换端点后重置映射与归属', async method => {
    const { props } = fixture()
    delete props.initialRecord
    props.entries = schemas; props.currentEntries = schemas; props.initialLink = { sourceSchemaId: 'notes', targetSchemaId: 'tags' }
    render(<LinkVisualEditor {...props} />)
    await screen.findByRole('option', { name: '知识组织' })
    const tab = (name: string) => fireEvent.click(screen.getByRole('tab', { name }))
    const managed = () => fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: 'managed' } })
    tab('数据映射')
    managed()
    fireEvent.click(screen.getByLabelText(/组合归属/))
    expect(owner().checked).toBe(false)
    fireEvent.click(owner())
    expect(screen.getByLabelText(/组合归属（来源/).matches(':disabled')).toBe(true)
    tab('业务定义')
    fireEvent.click(screen.getByRole('button', { name: '测试拖线' }))
    expect(screen.getByText(/请先在「数据映射」取消强制归属/)).toBeTruthy()
    tab('数据映射')
    expect(owner().checked).toBe(true)
    fireEvent.click(owner())
    tab('业务定义')
    for (const name of ['多对一', '多对多']) expect(screen.getByRole('option', { name }).matches(':disabled')).toBe(true)
    if (method === '拖线') fireEvent.click(screen.getByRole('button', { name: '测试拖线' }))
    else fireEvent.change(screen.getByLabelText(method), { target: { value: method === '来源模型' ? 'tags' : 'notes' } })
    expect(screen.getByRole('option', { name: '多对多' }).matches(':disabled')).toBe(false)
    tab('数据映射')
    expect((screen.getByLabelText('关系存储方式') as HTMLSelectElement).value).toBe('')
    managed()
    expect((screen.getByLabelText(/组合归属/) as HTMLInputElement).checked).toBe(false)
  })

  it('拖线与表单编辑共用新草稿，提交不带画布临时ID或布局信息', async () => {
    const { props, api } = fixture(undefined)
    delete props.initialRecord
    props.entries = schemas; props.currentEntries = schemas; props.initialLink = { sourceSchemaId: 'notes', targetSchemaId: 'tags' }
    render(<LinkVisualEditor {...props} />)
    expect((screen.getByLabelText('来源模型') as HTMLSelectElement).value).toBe('notes')
    fireEvent.click(screen.getByRole('button', { name: '测试拖线' }))
    expect((screen.getByLabelText('来源模型') as HTMLSelectElement).value).toBe('tags')
    expect((screen.getByLabelText('目标模型') as HTMLSelectElement).value).toBe('notes')
    fireEvent.change(screen.getByLabelText('业务名称'), { target: { value: '标签标记笔记' } })
    fireEvent.change(screen.getByLabelText('正向业务名称'), { target: { value: '标记笔记' } })
    fireEvent.change(screen.getByLabelText('反向业务名称'), { target: { value: '所属标签' } })
    await screen.findByRole('option', { name: '知识组织' })
    fireEvent.change(screen.getByLabelText('分组'), { target: { value: 'group' } })
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.createDefinition).toHaveBeenCalledTimes(1))
    expect(api.createDefinition.mock.calls[0][0]).toMatchObject({ id: '', tenantId: '', name: '标签标记笔记', link: { sourceSchemaId: 'tags', targetSchemaId: 'notes' } })
    expect(JSON.stringify(api.createDefinition.mock.calls[0][0])).not.toMatch(/position|unsaved-relation/)
  })

  it('已生效端点锁定，纯定义补映射并发布后绑定锁定，预览不写入', async () => {
    const { props, api } = fixture()
    render(<LinkVisualEditor {...props} />)
    expect((screen.getByLabelText('来源模型') as HTMLSelectElement).disabled).toBe(true)
    expect(screen.queryByRole('button', { name: '测试拖线' })).toBeNull()
    fireEvent.click(screen.getByRole('tab', { name: '数据映射' }))
    fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: 'managed' } })
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.saveDraft).toHaveBeenCalledWith('link', expect.objectContaining({ link: expect.objectContaining({ storageBinding: { mode: 'managed' } }) }), 'current-link'))
    fireEvent.click(screen.getByRole('button', { name: '预览计划' }))
    await screen.findByText('CREATE TABLE relation (...)')
    expect(api.publish).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: '发布定义' }))
    await screen.findByText('发布成功，当前定义已生效。')
    expect((screen.getByLabelText('关系存储方式') as HTMLSelectElement).disabled).toBe(true)
  })

  it('并发冲突保留本地草稿，未知发布结果暂停编辑并用原ETag恢复', async () => {
    const { props, api } = fixture()
    api.saveDraft.mockRejectedValueOnce(new ApiError(412, 'etag_mismatch', '已有更新'))
    const view = render(<LinkVisualEditor {...props} embedded />)
    expect(screen.queryByLabelText('关系画布测试替身')).toBeNull()
    fireEvent.change(screen.getByLabelText('业务名称'), { target: { value: '本地名称' } })
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    await screen.findByRole('alert')
    expect((screen.getByLabelText('业务名称') as HTMLInputElement).value).toBe('本地名称')
    expect((screen.getByRole('button', { name: '保存草稿' }) as HTMLButtonElement).disabled).toBe(true)
    view.unmount()
    const again = fixture()
    again.api.publish.mockRejectedValueOnce(new ApiError(0, 'network_error', '网络中断'))
    render(<LinkVisualEditor {...again.props} embedded />)
    fireEvent.click(screen.getByRole('button', { name: '确认生效状态' }))
    await screen.findByText('发布结果待确认')
    expect(screen.getByLabelText('业务名称').matches(':disabled')).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: '继续恢复发布' }))
    await screen.findByText('发布成功，当前定义已生效。')
    expect(again.api.publish).toHaveBeenNthCalledWith(2, 'link', 'current-link')
  })

  it('数据预览使用授权目录当前关系，缺失端点时不展示物理映射', async () => {
    const { props, api } = fixture({ ...current, status: 'draft', hasCurrent: true, etag: 'draft', definition: { ...current.definition, name: '草稿关系', link: { ...current.definition.link!, forwardName: '草稿正向名' } } })
    props.currentEntries = [...schemas, { ...current, definition: { ...current.definition, link: { ...current.definition.link!, storageBinding: { mode: 'managed' } } } }]
    const view = render(<LinkVisualEditor {...props} embedded />)
    fireEvent.click(screen.getByRole('tab', { name: '数据预览' }))
    expect(screen.getByRole('option', { name: /正向：笔记 → 标记标签 → 标签/ })).toBeTruthy()
    expect(screen.queryByRole('option', { name: /草稿正向名/ })).toBeNull()
    expect(api.query).not.toHaveBeenCalled()
    view.rerender(<LinkVisualEditor {...props} currentEntries={[schemas[0], current]} embedded />)
    fireEvent.click(screen.getByRole('tab', { name: '数据映射' }))
    expect(screen.getByText(/两个可见的已生效对象模型/)).toBeTruthy()
    expect(screen.queryByLabelText('关系存储方式')).toBeNull()
  })
})
