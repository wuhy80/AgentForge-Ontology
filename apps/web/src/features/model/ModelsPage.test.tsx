import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ApiClient, ApiError } from '../../lib/api'
import type { DefinitionRecord, Publication } from '../../lib/types'
import { ModelsPage } from './ModelsPage'

afterEach(cleanup)
const categories = [{ id: 'category', tenantId: 'tenant', name: '生产管理' }]
const groups = [{ id: 'group', tenantId: 'tenant', categoryId: 'category', name: '基础资料' }]
function record(status = 'draft', etag = 'saved-1'): DefinitionRecord {
  return { etag, status, hasCurrent: status === 'active', definition: {
    id: 'equipment', tenantId: 'tenant', kind: 'schema', categoryId: 'category', groupId: 'group', name: '生产设备',
    schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: 'name', name: '设备名称', dataType: 'string' }], indexes: [] },
  } }
}
function client(initial = record()) {
  return {
    listGroups: vi.fn().mockResolvedValue(groups), getDraft: vi.fn().mockResolvedValue(initial),
    getCurrent: vi.fn().mockResolvedValue(initial), createCategory: vi.fn(), createGroup: vi.fn(),
    createDefinition: vi.fn(), saveDraft: vi.fn(), preview: vi.fn().mockResolvedValue({ operationId: 'preview', status: 'preview', statements: ['CREATE TABLE test (...)'] }),
    publish: vi.fn(), getPublication: vi.fn(), listDataSources: vi.fn().mockResolvedValue([]), listSourceTables: vi.fn().mockResolvedValue([]), inspectSourceTable: vi.fn().mockResolvedValue({ columns: [], indexes: [] }),
    getSchemaStorageMapping: vi.fn().mockResolvedValue({ schemaId: initial.definition.id, definitionETag: initial.etag, managed: !initial.definition.schema?.storageBinding, mode: 'schema_2_db', primary: { dataSourceName: '平台默认存储', driver: 'mysql', namespace: 'data', table: 'entities', keyColumn: 'id' }, properties: [] }),
  }
}
function mount(api: ReturnType<typeof client>, entries = [record()]) {
  const refresh = vi.fn().mockResolvedValue(undefined)
  render(<ModelsPage api={api as unknown as ApiClient} categoryId='category' categories={categories} entries={entries} onRefresh={refresh} onQuery={vi.fn()} onOrganizations={vi.fn()} />)
  return refresh
}
async function edit() {
  await userEvent.click(screen.getByRole('button', { name: '编辑' }))
  return screen.findByRole('region', { name: '模型编辑' })
}
async function selectTab(editor: HTMLElement, name: string) {
  await userEvent.click(within(editor).getByRole('tab', { name }))
}
async function editProperty(editor: HTMLElement, index = 1) {
  await userEvent.click(within(editor).getByRole('button', { name: `编辑对象属性第${index}项` }))
  return screen.findByRole('dialog', { name: '编辑属性' })
}
async function renameProperty(editor: HTMLElement, name: string, index = 1) {
  const dialog = await editProperty(editor, index)
  await userEvent.clear(within(dialog).getByLabelText(`对象属性第${index}项名称`))
  await userEvent.type(within(dialog).getByLabelText(`对象属性第${index}项名称`), name)
  await userEvent.click(within(dialog).getByRole('button', { name: '应用修改' }))
}

describe('模型工作流', () => {
  it('模型地址直接读取独立编辑页，返回列表更新路由', async () => {
    const api = client()
    const onNavigate = vi.fn()
    render(<ModelsPage api={api as unknown as ApiClient} categoryId="category" categories={categories} entries={[record()]} onRefresh={vi.fn().mockResolvedValue(undefined)} onQuery={vi.fn()} onOrganizations={vi.fn()} route="models/equipment" onNavigate={onNavigate} />)
    const editor = await screen.findByRole('region', { name: '模型编辑' })
    expect(within(editor).getByRole('tab', { name: '属性配置', selected: true })).toBeTruthy()
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(screen.queryByRole('table', { name: '按分组排列的业务模型' })).toBeNull()
    expect(api.getDraft).toHaveBeenCalledWith('equipment')
    await userEvent.click(within(editor).getByRole('button', { name: '返回模型列表' }))
    expect(onNavigate).toHaveBeenCalledWith('models')
  })

  it('跨数据源属性保存完整关联映射并要求允许空值', async () => {
    const initial = record()
    initial.definition.schema!.storageBinding = { dataSourceId: 'source-a', table: 'equipment', idColumn: 'id' }
    initial.definition.schema!.properties[0].mapping = { dataSourceId: 'source-a', column: 'name' }
    const api = client(initial)
    api.listDataSources.mockResolvedValue([
      { id: 'source-a', tenantId: 'tenant', name: '设备库', driver: 'mysql', database: 'equipment', enabled: true, etag: 'a', tenantIsolation: 'dedicated' },
      { id: 'source-b', tenantId: 'tenant', name: '资产库', driver: 'postgresql', database: 'assets', enabled: true, etag: 'b', tenantIsolation: 'column' },
    ])
    api.saveDraft.mockImplementation(async (_id, definition) => ({ ...initial, definition, etag: 'saved-2' }))
    mount(api, [initial])
    const editor = await edit()
    await selectTab(editor, '属性配置')
    const propertyDialog = await editProperty(editor)
    await within(within(propertyDialog).getByLabelText('属性1数据源')).findByRole('option', { name: '资产库 · PostgreSQL' })
    fireEvent.change(within(propertyDialog).getByLabelText('属性1数据源'), { target: { value: 'source-b' } })
    fireEvent.change(within(propertyDialog).getByLabelText('属性1命名空间'), { target: { value: 'public' } })
    fireEvent.change(within(propertyDialog).getByLabelText('属性1来源表'), { target: { value: 'asset_details' } })
    fireEvent.change(within(propertyDialog).getByLabelText('属性1映射列'), { target: { value: 'asset_name' } })
    fireEvent.change(within(propertyDialog).getByLabelText('属性1关联键列'), { target: { value: 'equipment_id' } })
    fireEvent.change(within(propertyDialog).getByLabelText('属性1租户列'), { target: { value: 'tenant_id' } })
    await userEvent.click(within(propertyDialog).getByRole('button', { name: '应用修改' }))
    await userEvent.click(within(editor).getByRole('button', { name: '保存草稿' }))
    await within(editor).findByText('跨来源属性“设备名称”必须允许空值。')
    expect(api.saveDraft).not.toHaveBeenCalled()
    const nullableDialog = await editProperty(editor)
    await userEvent.click(within(nullableDialog).getByRole('checkbox', { name: '允许空值' }))
    await userEvent.click(within(nullableDialog).getByRole('button', { name: '应用修改' }))
    await userEvent.click(within(editor).getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.saveDraft).toHaveBeenCalledWith('equipment', expect.objectContaining({ schema: expect.objectContaining({ properties: [expect.objectContaining({ id: 'name', nullable: true, mapping: { dataSourceId: 'source-b', namespace: 'public', table: 'asset_details', column: 'asset_name', keyColumn: 'equipment_id', tenantColumn: 'tenant_id' } })] }) }), 'saved-1'))
  })

  it('取消属性弹窗同时丢弃业务名称和列映射编辑', async () => {
    const initial = record()
    initial.definition.schema!.storageBinding = { dataSourceId: 'source-a', table: 'equipment', idColumn: 'id' }
    initial.definition.schema!.properties[0].mapping = { dataSourceId: 'source-a', column: 'equipment_name' }
    const api = client(initial)
    api.listDataSources.mockResolvedValue([
      { id: 'source-a', tenantId: 'tenant', name: '设备库', driver: 'mysql', database: 'equipment', enabled: true, etag: 'a', tenantIsolation: 'dedicated' },
    ])
    api.saveDraft.mockImplementation(async (_id, definition) => ({ ...initial, definition, etag: 'saved-2' }))
    mount(api, [initial])
    const editor = await edit()
    await selectTab(editor, '属性配置')
    const dialog = await editProperty(editor)
    await userEvent.clear(within(dialog).getByLabelText('对象属性第1项名称'))
    await userEvent.type(within(dialog).getByLabelText('对象属性第1项名称'), '取消后的属性')
    fireEvent.change(within(dialog).getByLabelText('属性1映射列'), { target: { value: 'cancelled_column' } })
    await userEvent.click(within(dialog).getByRole('button', { name: '取消' }))
    expect(screen.queryByRole('dialog')).toBeNull()
    const reopened = await editProperty(editor)
    expect((within(reopened).getByLabelText('对象属性第1项名称') as HTMLInputElement).value).toBe('设备名称')
    expect((within(reopened).getByLabelText('属性1映射列') as HTMLInputElement).value).toBe('equipment_name')
    await userEvent.click(within(reopened).getByRole('button', { name: '取消' }))
    expect((within(editor).getByRole('button', { name: '保存草稿' }) as HTMLButtonElement).disabled).toBe(true)
    await selectTab(editor, '基础信息')
    await userEvent.clear(within(editor).getByLabelText('业务名称'))
    await userEvent.type(within(editor).getByLabelText('业务名称'), '设备配置')
    await userEvent.click(within(editor).getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.saveDraft).toHaveBeenCalledWith('equipment', expect.objectContaining({
      schema: expect.objectContaining({ properties: [expect.objectContaining({
        id: 'name', name: '设备名称', mapping: { dataSourceId: 'source-a', column: 'equipment_name' },
      })] }),
    }), 'saved-1'))
  })

  it('反向读取源列保留已有属性ID和中文名，迟到的目录结果不覆盖新绑定', async () => {
    const initial = record()
    initial.definition.schema!.mode = 'db_2_schema'
    initial.definition.schema!.storageBinding = { dataSourceId: 'source-a', table: 'equipment', idColumn: 'id' }
    initial.definition.schema!.properties[0].mapping = { dataSourceId: 'source-a', column: 'equipment_name' }
    const api = client(initial)
    api.listSourceTables.mockResolvedValue([{ namespace: 'business', name: 'equipment', type: 'table' }, { namespace: 'business', name: 'changed_table', type: 'table' }])
    api.inspectSourceTable.mockResolvedValue({ namespace: 'business', name: 'equipment', signature: 'snapshot', indexes: [], columns: [
      { name: 'id', databaseType: 'bigint', dataType: 'int64', nullable: false, primaryKey: true, generated: false, position: 1 },
      { name: 'equipment_name', databaseType: 'varchar(255)', dataType: 'string', nullable: true, primaryKey: false, generated: false, position: 2 },
    ] })
    api.saveDraft.mockImplementation(async (_id, definition) => ({ ...initial, definition, etag: 'saved-2' }))
    mount(api, [initial])
    const editor = await edit()
    await selectTab(editor, '基础信息')
    await userEvent.click(within(editor).getByRole('button', { name: '从主表读取属性' }))
    await within(editor).findByText(/已载入 1 个主表属性/)
    await selectTab(editor, '属性配置')
    expect(within(editor).getByText('设备名称')).toBeTruthy()
    await userEvent.click(within(editor).getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.saveDraft).toHaveBeenCalledWith('equipment', expect.objectContaining({ schema: expect.objectContaining({ properties: [expect.objectContaining({ id: 'name', name: '设备名称', mapping: expect.objectContaining({ column: 'equipment_name' }) })] }) }), 'saved-1'))
    let finish!: (value: unknown) => void
    api.inspectSourceTable.mockImplementationOnce(() => new Promise((resolve) => { finish = resolve }))
    await selectTab(editor, '基础信息')
    await userEvent.click(within(editor).getByRole('button', { name: '从主表读取属性' }))
    await userEvent.selectOptions(within(editor).getByLabelText('主表选择'), JSON.stringify(['business', 'changed_table']))
    await act(async () => finish({ namespace: 'business', name: 'equipment', columns: [], indexes: [], signature: 'late' }))
    expect((within(editor).getByLabelText('主表名称') as HTMLInputElement).value).toBe('changed_table')
    expect(within(editor).getByText('设备名称')).toBeTruthy()
    api.inspectSourceTable.mockResolvedValueOnce({ namespace: 'business', name: 'changed_table', signature: 'generated', indexes: [], columns: [
      { name: 'id', databaseType: 'bigint', dataType: 'int64', nullable: false, primaryKey: true, generated: true, position: 1 },
      { name: 'derived_name', databaseType: 'varchar(255)', dataType: 'string', nullable: false, primaryKey: false, generated: true, position: 2 },
    ] })
    await userEvent.click(within(editor).getByRole('button', { name: '从主表读取属性' }))
    await within(editor).findByText(/derived_name（生成列暂未支持）/)
    expect(within(editor).getByText('设备名称')).toBeTruthy()
  })

  it('已生效的正向绑定允许增加可空属性，已有属性和映射保持锁定', async () => {
    const initial = record('active')
    initial.definition.schema!.storageBinding = { dataSourceId: 'source-a', table: 'equipment', idColumn: 'id' }
    initial.definition.schema!.properties[0].mapping = { dataSourceId: 'source-a', column: 'name' }
    const api = client(initial)
    mount(api, [initial])
    const editor = await edit()
    await selectTab(editor, '属性配置')
    const existingDialog = await editProperty(editor)
    expect((within(existingDialog).getByLabelText('对象属性第1项类型') as HTMLSelectElement).disabled).toBe(true)
    expect((within(existingDialog).getByLabelText('属性1数据源') as HTMLSelectElement).disabled).toBe(true)
    await userEvent.click(within(existingDialog).getByRole('button', { name: '取消' }))
    await userEvent.click(within(editor).getByRole('button', { name: '添加属性' }))
    const newDialog = await screen.findByRole('dialog', { name: '添加属性' })
    expect((within(newDialog).getByLabelText('对象属性第2项类型') as HTMLSelectElement).disabled).toBe(false)
    expect((within(newDialog).getByRole('checkbox', { name: '允许空值' }) as HTMLInputElement).checked).toBe(true)
    expect((within(newDialog).getByRole('checkbox', { name: '允许空值' }) as HTMLInputElement).disabled).toBe(true)
    expect(within(editor).queryByRole('button', { name: '删除对象属性第1项' })).toBeNull()
  })

  it('多模型方案仅在同一用户和分类的新建表单中接续，编辑内容不会被覆盖', async () => {
    const api = {
      ...client(),
      metadataCapabilities: vi.fn().mockResolvedValue({ schemaSuggestions: true, schemaBundleSuggestions: true }),
      suggestSchemaBundle: vi.fn().mockResolvedValue({ schemas: [
        { name: '台账', properties: [{ name: '状态', dataType: 'string', required: true, enumName: '登记状态' }] },
      ], enums: [{ name: '登记状态', items: [{ code: 'new', label: '待登记' }] }], links: [] }),
    }
    function app(scope = 'tenant:user', categoryId = 'category', entries: DefinitionRecord[] = []) {
      return <ModelsPage api={api as unknown as ApiClient} categoryId={categoryId}
        categories={[...categories, { id: 'other', tenantId: 'tenant', name: '其他分类' }]} entries={entries}
        layoutScope={scope} onRefresh={vi.fn()} onQuery={vi.fn()} onOrganizations={vi.fn()} />
    }
    const view = render(app())
    const click = async (name: string) => fireEvent.click(await screen.findByRole('button', { name }))
    const open = async () => { await click('新建定义'); await click('AI 辅助建模') }
    const back = async () => { await click('取消'); await click('返回模型列表') }
    await open()
    fireEvent.change(screen.getByLabelText('建议范围'), { target: { value: 'bundle' } })
    fireEvent.change(screen.getByLabelText('业务需求'), { target: { value: '生成台账' } })
    await click('生成建议')
    expect((await screen.findByRole('button', { name: '填入台账' }) as HTMLButtonElement).disabled).toBe(true)
    await back()
    for (const next of [app('tenant:other'), app('tenant:user', 'other')]) {
      view.rerender(next)
      await open()
      expect((screen.getByLabelText('建议范围') as HTMLSelectElement).value).toBe('single')
      await back()
    }
    const published: DefinitionRecord = { status: 'active', etag: 'active', definition: {
      id: 'status', tenantId: 'tenant', categoryId: 'category', groupId: 'group', kind: 'enum', name: '登记状态',
      enum: { values: [{ code: 'new', label: '待登记' }] },
    } }
    view.rerender(app(undefined, undefined, [published]))
    await open()
    await click('填入台账')
    expect((screen.getByLabelText('业务名称') as HTMLInputElement).value).toBe('台账')
    await click('AI 辅助建模')
    expect((screen.getByRole('button', { name: '填入台账' }) as HTMLButtonElement).disabled).toBe(true)
    await click('清除方案')
    expect(screen.queryByRole('button', { name: '填入台账' })).toBeNull()
    expect(api.suggestSchemaBundle).toHaveBeenCalledTimes(1)
    expect(api.createDefinition).not.toHaveBeenCalled()
  })

  it('新建定义固定绑定顶部当前分类，仅允许该分类的分组', async () => {
    const secondCategory = { id: 'quality', tenantId: 'tenant', name: '质量管理' }
    const secondGroup = { id: 'quality-group', tenantId: 'tenant', categoryId: 'quality', name: '质检资料' }
    const api = client()
    api.listGroups.mockResolvedValue([...groups, secondGroup])
    render(<ModelsPage api={api as unknown as ApiClient} categoryId="quality" categories={[...categories, secondCategory]} entries={[]} onRefresh={vi.fn().mockResolvedValue(undefined)} onQuery={vi.fn()} onOrganizations={vi.fn()} />)
    expect(screen.queryByLabelText('按分类筛选')).toBeNull()
    expect(screen.queryByRole('button', { name: '管理分类' })).toBeNull()
    await userEvent.click(screen.getByRole('button', { name: '新建定义' }))
    const dialog = await screen.findByRole('region', { name: '模型编辑' })
    const category = within(dialog).getByLabelText('分类') as HTMLInputElement
    expect(category.value).toBe('质量管理')
    expect(category.readOnly).toBe(true)
    expect(api.listGroups).toHaveBeenCalledWith('quality', expect.any(AbortSignal))
    await within(dialog).findByRole('option', { name: '质检资料' })
    expect(within(dialog).queryByRole('option', { name: '基础资料' })).toBeNull()
    fireEvent.change(within(dialog).getByLabelText('分组'), { target: { value: secondGroup.id } })
    await userEvent.type(within(dialog).getByLabelText('业务名称'), '质检项目')
    await selectTab(dialog, '属性配置')
    await renameProperty(dialog, '项目名称')
    const created = record()
    Object.assign(created.definition, { categoryId: 'quality', groupId: secondGroup.id, name: '质检项目' })
    created.definition.schema!.properties[0].name = '项目名称'
    api.createDefinition.mockResolvedValue(created)
    await userEvent.click(within(dialog).getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.createDefinition).toHaveBeenCalledWith(expect.objectContaining({ categoryId: 'quality', groupId: secondGroup.id })))
  })

  it('未选择分类或当前分类没有分组时引导独立管理页', async () => {
    const api = client()
    api.listGroups.mockResolvedValue([])
    const onOrganizations = vi.fn()
    const props = { api: api as unknown as ApiClient, categories, entries: [], onRefresh: vi.fn().mockResolvedValue(undefined), onQuery: vi.fn(), onOrganizations }
    const view = render(<ModelsPage {...props} categoryId="" />)
    expect(screen.getByText('先选择当前业务分类')).toBeTruthy()
    expect((screen.getByRole('button', { name: '新建定义' }) as HTMLButtonElement).disabled).toBe(true)
    await userEvent.click(screen.getByRole('button', { name: '前往分类与分组' }))
    expect(onOrganizations).toHaveBeenCalledTimes(1)
    expect(api.listGroups).not.toHaveBeenCalled()
    view.rerender(<ModelsPage {...props} categoryId="category" />)
    await userEvent.click(screen.getByRole('button', { name: '新建定义' }))
    const dialog = await screen.findByRole('region', { name: '模型编辑' })
    await within(dialog).findByText('当前分类还没有分组，请前往「分类与分组」创建分组后再新建定义。')
    await userEvent.type(within(dialog).getByLabelText('业务名称'), '尚无分组')
    expect((within(dialog).getByRole('button', { name: '保存草稿' }) as HTMLButtonElement).disabled).toBe(true)
    await userEvent.click(within(dialog).getByRole('button', { name: '前往分类与分组' }))
    expect(onOrganizations).toHaveBeenCalledTimes(2)
    expect(api.createDefinition).not.toHaveBeenCalled()
  })

  it('目录与统计限定当前分类，关系仍可引用其他分类的已授权模型', async () => {
    const other = record('active')
    Object.assign(other.definition, { id: 'quality-model', categoryId: 'quality', groupId: 'quality-group', name: '检验报告' })
    const api = client()
    const props = { api: api as unknown as ApiClient, categoryId: 'category', categories: [...categories, { id: 'quality', tenantId: 'tenant', name: '质量管理' }], entries: [record('active'), other], onRefresh: vi.fn().mockResolvedValue(undefined), onQuery: vi.fn(), onOrganizations: vi.fn() }
    const view = render(<ModelsPage {...props} route="models" />)
    expect(screen.getByText('1 个已加载定义')).toBeTruthy()
    expect(screen.queryByRole('button', { name: '检验报告' })).toBeNull()
    view.rerender(<ModelsPage {...props} route="models?kind=link" />)
    expect(screen.getByText('0 个已加载定义')).toBeTruthy()
    await userEvent.click(screen.getByRole('button', { name: '新建定义' }))
    const dialog = await screen.findByRole('region', { name: '模型编辑' })
    expect(within(within(dialog).getByLabelText('来源模型')).getByRole('option', { name: '质量管理 / 检验报告' })).toBeTruthy()
  })

  it('从分类与分组返回时刷新可选分组，保留尚未保存的模型表单', async () => {
    const api = client()
    api.listGroups.mockResolvedValueOnce([])
    const onOrganizations = vi.fn()
    const props = { api: api as unknown as ApiClient, categoryId: 'category', categories, entries: [], onRefresh: vi.fn().mockResolvedValue(undefined), onQuery: vi.fn(), onOrganizations }
    const view = render(<ModelsPage {...props} active />)
    await userEvent.click(screen.getByRole('button', { name: '新建定义' }))
    const dialog = await screen.findByRole('region', { name: '模型编辑' })
    await within(dialog).findByText('当前分类还没有分组，请前往「分类与分组」创建分组后再新建定义。')
    await userEvent.type(within(dialog).getByLabelText('业务名称'), '待完成的设备模型')
    await selectTab(dialog, '属性配置')
    await renameProperty(dialog, '设备编码')
    await selectTab(dialog, '基础信息')
    await userEvent.click(within(dialog).getByRole('button', { name: '前往分类与分组' }))
    expect(onOrganizations).toHaveBeenCalledTimes(1)
    const groupsSignal = api.listGroups.mock.calls[0][1] as AbortSignal
    view.rerender(<ModelsPage {...props} active={false} />)
    expect(groupsSignal.aborted).toBe(true)
    api.listGroups.mockResolvedValue(groups)
    expect(api.listGroups).toHaveBeenCalledTimes(1)
    view.rerender(<ModelsPage {...props} active />)
    await within(dialog).findByRole('option', { name: '基础资料' })
    expect(api.listGroups).toHaveBeenCalledTimes(2)
    expect((within(dialog).getByLabelText('业务名称') as HTMLInputElement).value).toBe('待完成的设备模型')
    await selectTab(dialog, '属性配置')
    expect(within(within(dialog).getByRole('table', { name: '对象属性列表' })).getByText('设备编码')).toBeTruthy()
    await selectTab(dialog, '基础信息')
    fireEvent.change(within(dialog).getByLabelText('分组'), { target: { value: 'group' } })
    expect((within(dialog).getByRole('button', { name: '保存草稿' }) as HTMLButtonElement).disabled).toBe(false)
  })

  it('分类切换关闭旧编辑并重置搜索，迟到的旧定义读取不会打开新分类编辑器', async () => {
    const api = client()
    let finishRead!: (value: DefinitionRecord) => void
    api.getDraft.mockImplementationOnce(() => new Promise((resolve) => { finishRead = resolve }))
    const secondCategory = { id: 'quality', tenantId: 'tenant', name: '质量管理' }
    const props = { api: api as unknown as ApiClient, categories: [...categories, secondCategory], entries: [record()], onRefresh: vi.fn().mockResolvedValue(undefined), onQuery: vi.fn(), onOrganizations: vi.fn() }
    const view = render(<ModelsPage {...props} categoryId="category" />)
    await userEvent.type(screen.getByLabelText('搜索业务模型'), '生产')
    await userEvent.click(screen.getByRole('button', { name: '编辑' }))
    view.rerender(<ModelsPage {...props} categoryId="quality" />)
    await act(async () => finishRead(record()))
    expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull()
    expect((screen.getByLabelText('搜索业务模型') as HTMLInputElement).value).toBe('')
    expect(screen.queryByRole('button', { name: '生产设备' })).toBeNull()
    await userEvent.click(screen.getByRole('button', { name: '新建定义' }))
    const dialog = await screen.findByRole('region', { name: '模型编辑' })
    expect((within(dialog).getByLabelText('分类') as HTMLInputElement).value).toBe('质量管理')
    view.rerender(<ModelsPage {...props} categoryId="category" />)
    expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull()
  })

  it('未确认发布按分类保留，切回原分类后仍可恢复', async () => {
    const api = client()
    const publication = { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'activation_pending' }
    api.publish.mockRejectedValue(new ApiError(503, 'activation_pending', '等待激活', publication))
    const props = { api: api as unknown as ApiClient, categories: [...categories, { id: 'quality', tenantId: 'tenant', name: '质量管理' }], entries: [record()], onRefresh: vi.fn().mockResolvedValue(undefined), onQuery: vi.fn(), onOrganizations: vi.fn() }
    const view = render(<ModelsPage {...props} categoryId="category" />)
    const dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await within(dialog).findByText('发布结果待确认')
    view.rerender(<ModelsPage {...props} categoryId="quality" />)
    expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull()
    expect(screen.queryByRole('region', { name: '待恢复的发布' })).toBeNull()
    view.rerender(<ModelsPage {...props} categoryId="category" />)
    await userEvent.click(screen.getByRole('button', { name: /生产设备.*等待激活.*恢复发布/ }))
    expect(within(await screen.findByRole('region', { name: '模型编辑' })).getByRole('button', { name: /继续恢复发布/ })).toBeTruthy()
  })

  it('切换分类后迟到的发布结果仅保留原分类恢复意图', async () => {
    const api = client()
    let rejectPublication!: (cause: unknown) => void
    api.publish.mockImplementation(() => new Promise((_, reject) => { rejectPublication = reject }))
    const props = { api: api as unknown as ApiClient, categories: [...categories, { id: 'quality', tenantId: 'tenant', name: '质量管理' }], entries: [record()], onRefresh: vi.fn().mockResolvedValue(undefined), onQuery: vi.fn(), onOrganizations: vi.fn() }
    const view = render(<ModelsPage {...props} categoryId="category" />)
    const dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await waitFor(() => expect(api.publish).toHaveBeenCalledTimes(1))
    view.rerender(<ModelsPage {...props} categoryId="quality" />)
    await act(async () => rejectPublication(new ApiError(503, 'prepare_failed', '等待恢复', { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'prepare_failed' })))
    expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull()
    expect(screen.queryByRole('region', { name: '待恢复的发布' })).toBeNull()
    view.rerender(<ModelsPage {...props} categoryId="category" />)
    expect(screen.getByRole('button', { name: /生产设备.*等待确认.*恢复发布/ })).toBeTruthy()
  })

  it('服务器返回其他分类的定义时拒绝在当前分类打开', async () => {
    const api = client()
    const other = record()
    other.definition.categoryId = 'quality'
    api.getDraft.mockResolvedValue(other)
    mount(api)
    await userEvent.click(screen.getByRole('button', { name: '编辑' }))
    await screen.findByText('定义不属于当前分类，请切换顶部分类后重新打开。')
    expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull()
  })

  it('未保存编辑不能发布，保存后以服务器返回的新 etag 发布', async () => {
    const api = client()
    mount(api)
    const dialog = await edit()
    const name = within(dialog).getByLabelText('业务名称')
    await userEvent.clear(name); await userEvent.type(name, '设备档案')
    expect((within(dialog).getByRole('button', { name: /发布定义/ }) as HTMLButtonElement).disabled).toBe(true)
    const saved = record('draft', 'saved-2'); saved.definition.name = '设备档案'
    api.saveDraft.mockResolvedValue(saved)
    await userEvent.click(within(dialog).getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.saveDraft).toHaveBeenCalledWith('equipment', expect.objectContaining({ name: '设备档案' }), 'saved-1'))
    api.publish.mockResolvedValue({ id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'succeeded' })
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await waitFor(() => expect(api.publish).toHaveBeenCalledWith('equipment', 'saved-2'))
    await screen.findByText('发布成功，当前定义已生效。')
  })

  it('503 关闭编辑器后仍可恢复相同内容和 etag', async () => {
    const api = client()
    const publication: Publication = { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'activation_pending' }
    api.publish.mockRejectedValueOnce(new ApiError(503, 'activation_pending', '等待激活', publication)).mockResolvedValueOnce({ ...publication, status: 'succeeded' })
    mount(api)
    let dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await within(dialog).findByText('发布结果待确认')
    expect((within(dialog).getByLabelText('业务名称') as HTMLInputElement).closest('fieldset')?.disabled).toBe(true)
    await userEvent.click(within(dialog).getByRole('button', { name: '返回模型列表' }))
    expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull()
    await userEvent.click(screen.getByRole('button', { name: /生产设备.*等待激活.*恢复发布/ }))
    dialog = await screen.findByRole('region', { name: '模型编辑' })
    await userEvent.click(within(dialog).getByRole('button', { name: /继续恢复发布/ }))
    await within(dialog).findByText('发布成功，当前定义已生效。')
    expect(api.publish.mock.calls).toEqual([['equipment', 'saved-1'], ['equipment', 'saved-1']])
    expect(screen.queryByRole('region', { name: '待恢复的发布' })).toBeNull()
  })

  it('网络响应丢失也保留可重试的发布状态', async () => {
    const api = client()
    api.publish.mockRejectedValue(new ApiError(0, 'network_error', '连接中断'))
    mount(api)
    const dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await within(dialog).findByText('发布结果待确认')
    expect(within(dialog).getByRole('button', { name: /继续恢复发布/ })).toBeTruthy()
  })

  it('412 保留本地编辑且已生效模型的结构保持锁定', async () => {
    const initial = record('active')
    const api = client(initial)
    api.saveDraft.mockRejectedValue(new ApiError(412, 'precondition_failed', '内容已改变'))
    mount(api, [initial])
    const dialog = await edit()
    await selectTab(dialog, '属性配置')
    const propertyDialog = await editProperty(dialog)
    expect((within(propertyDialog).getByLabelText('对象属性第1项类型') as HTMLSelectElement).disabled).toBe(true)
    await userEvent.click(within(propertyDialog).getByRole('button', { name: '取消' }))
    await selectTab(dialog, '基础信息')
    const name = within(dialog).getByLabelText('业务名称')
    await userEvent.clear(name); await userEvent.type(name, '本地设备名称')
    await userEvent.click(within(dialog).getByRole('button', { name: '保存草稿' }))
    await within(dialog).findByText(/服务器内容已改变，本地编辑仍然保留/)
    expect((name as HTMLInputElement).value).toBe('本地设备名称')
    expect((within(dialog).getByRole('button', { name: '保存草稿' }) as HTMLButtonElement).disabled).toBe(true)
  })

  it('新对象表单先保存属性，再以返回的稳定绑定建立索引', async () => {
    const api = client()
    mount(api, [])
    await userEvent.click(screen.getByRole('button', { name: '新建定义' }))
    const dialog = await screen.findByRole('region', { name: '模型编辑' })
    await userEvent.type(within(dialog).getByLabelText('业务名称'), '车间')
    await waitFor(() => expect(within(dialog).getByRole('option', { name: '基础资料' })).toBeTruthy())
    fireEvent.change(within(dialog).getByLabelText('分组'), { target: { value: 'group' } })
    await selectTab(dialog, '属性配置')
    await renameProperty(dialog, '车间编码')
    await selectTab(dialog, '索引信息')
    expect((within(dialog).getByRole('button', { name: '添加索引' }) as HTMLButtonElement).disabled).toBe(true)
    const created = record(); created.definition.name = '车间'; created.definition.schema!.properties[0].name = '车间编码'
    api.createDefinition.mockResolvedValue(created)
    await userEvent.click(within(dialog).getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect((within(dialog).getByRole('button', { name: '添加索引' }) as HTMLButtonElement).disabled).toBe(false))
    await userEvent.click(within(dialog).getByRole('button', { name: '添加索引' }))
    await userEvent.type(within(dialog).getByLabelText('索引1名称'), '编码唯一')
    fireEvent.change(within(dialog).getByLabelText('索引1第一个属性'), { target: { value: 'name' } })
    const saved = structuredClone(created); saved.etag = 'indexed'; saved.definition.schema!.indexes = [{ id: 'index', name: '编码唯一', unique: false, fieldIds: ['name'] }]
    api.saveDraft.mockResolvedValue(saved)
    await userEvent.click(within(dialog).getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.saveDraft).toHaveBeenCalledWith('equipment', expect.objectContaining({ schema: expect.objectContaining({ indexes: [expect.objectContaining({ fieldIds: ['name'] })] }) }), 'saved-1'))
  })

  it('对象属性和索引到达存储上限后停止添加，已有属性仍可选择当前枚举', async () => {
    const initial = record()
    initial.definition.schema!.properties = Array.from({ length: 100 }, (_, index) => ({ id: `field-${index}`, name: `属性${index}`, dataType: 'int64' }))
    initial.definition.schema!.properties[0].dataType = 'string'
    initial.definition.schema!.indexes = Array.from({ length: 32 }, (_, index) => ({ id: `index-${index}`, name: `索引${index}`, unique: false, fieldIds: ['field-0'] }))
    const enumeration: DefinitionRecord = { etag: 'enum', status: 'active', hasCurrent: true, definition: { id: 'enum', tenantId: 'tenant', categoryId: 'category', groupId: 'group', name: '设备状态', kind: 'enum', enum: { values: [{ code: 'READY', label: '就绪' }] } } }
    const api = client(initial)
    mount(api, [initial, enumeration])
    await userEvent.click(screen.getByRole('button', { name: '生产设备' }))
    const dialog = await screen.findByRole('region', { name: '模型编辑' })
    await selectTab(dialog, '属性配置')
    expect((within(dialog).getByRole('button', { name: '添加属性' }) as HTMLButtonElement).disabled).toBe(true)
    const property = await editProperty(dialog)
    expect(within(property).getByLabelText('对象属性第1项枚举')).toBeTruthy()
    expect(within(property).getByRole('option', { name: '设备状态' })).toBeTruthy()
    await userEvent.click(within(property).getByRole('button', { name: '取消' }))
    await selectTab(dialog, '索引信息')
    expect((within(dialog).getByRole('button', { name: '添加索引' }) as HTMLButtonElement).disabled).toBe(true)
  }, 15000)

  it('保存刷新完成后目录服从最新远端内容，不被本地副本长期覆盖', async () => {
    const api = client()
    const onRefresh = vi.fn().mockResolvedValue(undefined)
    const props = { api: api as unknown as ApiClient, categoryId: 'category', categories, onOrganizations: vi.fn(), onRefresh, onQuery: vi.fn() }
    const view = render(<ModelsPage {...props} entries={[record()]} />)
    const dialog = await edit()
    const name = within(dialog).getByLabelText('业务名称')
    await userEvent.clear(name); await userEvent.type(name, '我的草稿')
    const saved = record('draft', 'saved-2'); saved.definition.name = '我的草稿'
    api.saveDraft.mockResolvedValue(saved)
    await userEvent.click(within(dialog).getByRole('button', { name: '保存草稿' }))
    await within(dialog).findByText('草稿已保存。可以继续配置索引、预览存储计划或发布。')
    await userEvent.click(within(dialog).getByRole('button', { name: '返回模型列表' }))
    const external = record('draft', 'external'); external.definition.name = '其他协作者的新名称'
    view.rerender(<ModelsPage {...props} entries={[external]} />)
    expect(screen.getByRole('button', { name: '其他协作者的新名称' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: '我的草稿' })).toBeNull()
  })

  it('目录刷新失败并清空授权目录时不残留乐观副本', async () => {
    const api = client()
    const onRefresh = vi.fn().mockRejectedValue(new Error('目录不可用'))
    const props = { api: api as unknown as ApiClient, categoryId: 'category', categories, onOrganizations: vi.fn(), onRefresh, onQuery: vi.fn() }
    const view = render(<ModelsPage {...props} entries={[record()]} />)
    const dialog = await edit()
    const name = within(dialog).getByLabelText('业务名称')
    await userEvent.clear(name); await userEvent.type(name, '仍保存在服务器的草稿')
    const saved = record('draft', 'saved-2'); saved.definition.name = '仍保存在服务器的草稿'
    api.saveDraft.mockResolvedValue(saved)
    await userEvent.click(within(dialog).getByRole('button', { name: '保存草稿' }))
    await within(dialog).findByText('草稿已保存，目录刷新失败；可稍后刷新目录。')
    view.rerender(<ModelsPage {...props} entries={[]} />)
    await userEvent.click(within(dialog).getByRole('button', { name: '返回模型列表' }))
    expect(screen.queryByRole('button', { name: '仍保存在服务器的草稿' })).toBeNull()
    expect(screen.getByText('从第一个业务对象开始')).toBeTruthy()
  })

  it('目录编辑授权被拒绝时关闭旧草稿和待恢复记录，但保留新建入口', async () => {
    const api = client()
    const initial = record()
    const onRefresh = vi.fn().mockResolvedValue(undefined)
    const props = { api: api as unknown as ApiClient, categoryId: 'category', categories, onOrganizations: vi.fn(), onRefresh, onQuery: vi.fn() }
    const view = render(<ModelsPage {...props} entries={[initial]} />)
    const publication = { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'prepare_failed' }
    api.publish.mockRejectedValue(new ApiError(503, 'prepare_failed', '等待恢复', publication))
    const dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await within(dialog).findByText('发布结果待确认')
    view.rerender(<ModelsPage {...props} entries={[]} draftDirectoryDenied />)
    await waitFor(() => expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull())
    expect(screen.queryByRole('region', { name: '待恢复的发布' })).toBeNull()
    expect(screen.queryByText('生产设备')).toBeNull()
    await userEvent.click(screen.getByRole('button', { name: '新建定义' }))
    expect((within(await screen.findByRole('region', { name: '模型编辑' })).getByLabelText('业务名称') as HTMLInputElement).value).toBe('')
  })

  it('重开待恢复记录先重新验证草稿授权，403 时清除旧缓存', async () => {
    const api = client()
    api.publish.mockRejectedValue(new ApiError(503, 'prepare_failed', '等待恢复', { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'prepare_failed' }))
    mount(api)
    const dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await within(dialog).findByText('发布结果待确认')
    await userEvent.click(within(dialog).getByRole('button', { name: '返回模型列表' }))
    api.getDraft.mockRejectedValue(new ApiError(403, 'forbidden', '无权读取此草稿'))
    await userEvent.click(screen.getByRole('button', { name: /生产设备.*等待确认.*恢复发布/ }))
    await screen.findByText('无权读取此草稿')
    expect(api.getDraft).toHaveBeenCalledTimes(2)
    expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull()
    expect(screen.queryByRole('region', { name: '待恢复的发布' })).toBeNull()
  })

  it('已提交操作的草稿消失后仅以相同摘要的已授权当前态恢复', async () => {
    const api = client()
    const publication = { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'activation_pending' }
    api.publish.mockRejectedValueOnce(new ApiError(503, 'activation_pending', '等待激活', publication)).mockResolvedValueOnce({ ...publication, status: 'succeeded' })
    mount(api)
    let dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await within(dialog).findByText('发布结果待确认')
    await userEvent.click(within(dialog).getByRole('button', { name: '返回模型列表' }))
    api.getDraft.mockRejectedValue(new ApiError(404, 'not_found', '没有草稿'))
    api.getCurrent.mockResolvedValue(record('active'))
    await userEvent.click(screen.getByRole('button', { name: /生产设备.*等待激活.*恢复发布/ }))
    dialog = await screen.findByRole('region', { name: '模型编辑' })
    expect(api.getCurrent).toHaveBeenCalledWith('equipment')
    await userEvent.click(within(dialog).getByRole('button', { name: /继续恢复发布/ }))
    await within(dialog).findByText('发布成功，当前定义已生效。')
    expect(api.publish.mock.calls).toEqual([['equipment', 'saved-1'], ['equipment', 'saved-1']])
  })

  it('待恢复内容与已授权当前摘要不同则清理旧候选，禁止回填缓存', async () => {
    const api = client()
    api.publish.mockRejectedValue(new ApiError(503, 'prepare_failed', '等待恢复', { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'prepare_failed' }))
    mount(api)
    const dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await within(dialog).findByText('发布结果待确认')
    await userEvent.click(within(dialog).getByRole('button', { name: '返回模型列表' }))
    api.getDraft.mockRejectedValue(new ApiError(404, 'not_found', '没有草稿'))
    api.getCurrent.mockResolvedValue(record('active', 'different-current'))
    await userEvent.click(screen.getByRole('button', { name: /生产设备.*等待确认.*恢复发布/ }))
    await screen.findByText(/待恢复内容已改变，已清除旧草稿缓存/)
    expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull()
    expect(screen.queryByRole('region', { name: '待恢复的发布' })).toBeNull()
  })

  it('逐对象编辑授权撤销导致草稿被目录过滤时也清除已打开的私有候选', async () => {
    const initial = record('draft', 'private-draft'); initial.hasCurrent = true; initial.definition.name = '仅编辑者可见的草稿'
    const api = client(initial)
    api.publish.mockRejectedValue(new ApiError(503, 'prepare_failed', '等待恢复', { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'prepare_failed' }))
    const props = { api: api as unknown as ApiClient, categoryId: 'category', categories, onOrganizations: vi.fn(), onRefresh: vi.fn().mockResolvedValue(undefined), onQuery: vi.fn() }
    const view = render(<ModelsPage {...props} entries={[initial]} />)
    const dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await within(dialog).findByText('发布结果待确认')
    const current = record('active', 'public-current')
    view.rerender(<ModelsPage {...props} entries={[current]} />)
    await waitFor(() => expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull())
    expect(screen.queryByText('仅编辑者可见的草稿')).toBeNull()
    expect(screen.queryByRole('region', { name: '待恢复的发布' })).toBeNull()
    expect(screen.getByRole('button', { name: '生产设备' })).toBeTruthy()
  })

  it('目录撤权后迟到的发布响应不能重新创建私有候选缓存', async () => {
    const api = client()
    let rejectPublication!: (cause: unknown) => void
    api.publish.mockImplementation(() => new Promise((_, reject) => { rejectPublication = reject }))
    const props = { api: api as unknown as ApiClient, categoryId: 'category', categories, onOrganizations: vi.fn(), onRefresh: vi.fn().mockResolvedValue(undefined), onQuery: vi.fn() }
    const view = render(<ModelsPage {...props} entries={[record()]} />)
    const dialog = await edit()
    await userEvent.click(within(dialog).getByRole('button', { name: /发布定义/ }))
    await waitFor(() => expect(api.publish).toHaveBeenCalledTimes(1))
    view.rerender(<ModelsPage {...props} entries={[]} draftDirectoryDenied />)
    rejectPublication(new ApiError(503, 'prepare_failed', '等待恢复', { id: 'operation', tenantId: 'tenant', definitionId: 'equipment', status: 'prepare_failed' }))
    await waitFor(() => expect(screen.queryByRole('region', { name: '模型编辑' })).toBeNull())
    expect(screen.queryByRole('region', { name: '待恢复的发布' })).toBeNull()
  })
})
