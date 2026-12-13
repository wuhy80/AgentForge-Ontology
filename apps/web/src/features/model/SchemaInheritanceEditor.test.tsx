import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ApiClient } from '../../lib/api'
import type { DefinitionRecord, Schema } from '../../lib/types'
import { inheritSchema, SchemaInheritanceEditor } from './SchemaInheritanceEditor'
import { SchemaPropertiesEditor } from './SchemaPropertiesEditor'
import { ModelEditor } from './ModelEditor'

afterEach(cleanup)
const base: DefinitionRecord = { status: 'active', etag: 'base', definition: { id: 'base', tenantId: 't', categoryId: 'c', groupId: 'g', kind: 'schema', name: '设备', schema: { abstract: true, mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: 'code', name: '编码', dataType: 'string', required: true }], indexes: [{ id: 'unique', name: '编码唯一', unique: true, fieldIds: ['code'] }] } } }
const local: Schema = { mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: 'power', name: '功率', dataType: 'decimal', precision: 18, scale: 3 }] }
it('选择父模型生成只读来源预览，保持原字段ID与本地字段', async () => {
  const change = vi.fn()
  render(<SchemaInheritanceEditor schema={local} schemaId="child" schemas={[base]} locked={false} disabled={false} onChange={change} />)
  await userEvent.selectOptions(screen.getByRole('combobox', { name: '父模型' }), 'base')
  const next = change.mock.lastCall![0] as Schema
  expect(next.properties.map(field => [field.id, field.inheritedFrom])).toEqual([['code', 'base'], ['power', undefined]])
  expect(next.indexes?.[0]).toMatchObject({ id: 'unique', inheritedFrom: 'base' })
  expect(base.definition.schema?.properties[0].inheritedFrom).toBeUndefined()
  expect(inheritSchema(next).properties).toEqual(local.properties)
})
it('已发布继承配置锁定，继承属性不开放编辑和删除', async () => {
  const schema = inheritSchema(local, base)
  render(<><SchemaInheritanceEditor schema={schema} schemaId="child" schemas={[base]} locked disabled={false} onChange={vi.fn()} />
    <SchemaPropertiesEditor api={{ listDataSources: vi.fn().mockResolvedValue([]) } as unknown as ApiClient} schema={schema} inheritanceSources={{ base: '设备' }} locked={false} allowAppend={false} disabled={false} active draft maxProperties={100} onChange={vi.fn()} /></>)
  expect((screen.getByRole('combobox', { name: '父模型' }) as HTMLSelectElement).disabled).toBe(true)
  expect((screen.getByRole('checkbox', { name: /抽象模型/ }) as HTMLInputElement).disabled).toBe(true)
  const table = screen.getByRole('table', { name: '对象属性列表' })
  expect(within(table).queryByRole('button', { name: '编辑对象属性第1项' })).toBeNull()
  expect(within(table).queryByRole('button', { name: '删除对象属性第1项' })).toBeNull()
  expect(within(table).getByText('继承自 设备')).toBeTruthy()
  expect(within(table).getByRole('button', { name: '编辑对象属性第2项' })).toBeTruthy()
})
it('已声明抽象转换能力时只允许编辑抽象选择，父模型仍锁定', async () => {
  const change = vi.fn()
  render(<SchemaInheritanceEditor schema={local} schemaId="child" schemas={[base]} locked disabled={false} allowAbstractChange onChange={change} />)
  expect((screen.getByRole('combobox', { name: '父模型' }) as HTMLSelectElement).disabled).toBe(true)
  const abstract = screen.getByRole('checkbox', { name: /抽象模型/ }) as HTMLInputElement
  expect(abstract.disabled).toBe(false)
  await userEvent.click(abstract)
  expect(change.mock.lastCall![0].abstract).toBe(true)
  expect(screen.getByText(/保存草稿，再预览继承族计划/)).toBeTruthy()
})
it('换父能力开放父选择，保留声明只读显示原声明者与承担模型', async () => {
  const change = vi.fn()
  const schema = { ...local, retainedDeclarations: [{ kind: 'field' as const, id: 'old-field', declaredBy: 'base', retainedBy: 'child' }, { kind: 'droppedField' as const, id: 'old-gone', declaredBy: 'base', retainedBy: 'child' }] }
  render(<SchemaInheritanceEditor schema={schema} schemaId="child" schemas={[base]} locked disabled={false} allowReparent onChange={change} />)
  const parent = screen.getByRole('combobox', { name: '父模型' }) as HTMLSelectElement
  expect(parent.disabled).toBe(false)
  await userEvent.click(screen.getByText('核对换父后保留的声明'))
  const retained = screen.getByRole('table', { name: '换父保留的声明' })
  expect(within(retained).getAllByText('设备')).toHaveLength(2)
  expect(within(retained).getAllByText('本模型')).toHaveLength(2)
  expect(within(retained).queryByRole('button')).toBeNull()
  await userEvent.selectOptions(parent, 'base')
  expect(change.mock.lastCall![0].baseSchemaRef).toEqual({ id: 'base' })
  expect(screen.getByText(/不会自动删除旧列或按同名接管/)).toBeTruthy()
})
it('模型继承编辑使用Metadata能力和当前态父目录，不依赖业务查询服务', async () => {
  const record: DefinitionRecord = { status: 'draft', etag: 'child', definition: { id: 'child', tenantId: 't', categoryId: 'c', groupId: 'g', kind: 'schema', name: '电机', schema: local } }
  const dataCapabilities = vi.fn().mockRejectedValue(new Error('业务查询暂不可用'))
  const api = { metadataCapabilities: vi.fn().mockResolvedValue({ schemaInheritance: true }), dataCapabilities,
    listGroups: vi.fn().mockResolvedValue([{ id: 'g', categoryId: 'c', tenantId: 't', name: '设备' }]), listDataSources: vi.fn().mockResolvedValue([]) }
  render(<ModelEditor api={api as unknown as ApiClient} categoryId="c" categories={[{ id: 'c', tenantId: 't', name: '业务' }]} entries={[record]} currentEntries={[base]} initialRecord={record} initialKind="schema" onClose={vi.fn()} onOrganizations={vi.fn()} onSaved={vi.fn()} onPending={vi.fn()} onPublished={vi.fn()} />)
  await userEvent.click(screen.getByRole('tab', { name: '基础信息' }))
  const parent = await screen.findByRole('combobox', { name: '父模型' })
  expect(within(parent).getByRole('option', { name: '设备（抽象模型）' })).toBeTruthy()
  expect(dataCapabilities).not.toHaveBeenCalled()
})
it('父历史删除标记预览保留原声明来源，只读展示且移除父选择时不转为本地删除', async () => {
  const parent = structuredClone(base)
  parent.definition.schema!.droppedFieldIds = ['parent-gone']
  parent.definition.schema!.inheritedDroppedFields = [{ fieldId: 'ancestor-gone', inheritedFrom: 'ancestor' }]
  const inherited = inheritSchema(local, parent)
  expect(inherited.inheritedDroppedFields).toEqual([{ fieldId: 'ancestor-gone', inheritedFrom: 'ancestor' }, { fieldId: 'parent-gone', inheritedFrom: 'base' }])
  expect(inherited.droppedFieldIds).toBeUndefined()
  const ancestor = { ...base, definition: { ...base.definition, id: 'ancestor', name: '基础资产' } }
  render(<SchemaInheritanceEditor schema={inherited} schemaId="child" schemas={[parent, ancestor]} locked disabled={false} onChange={vi.fn()} />)
  await userEvent.click(screen.getByText('查看继承的永久删除标记'))
  const table = screen.getByRole('table', { name: '继承的永久删除标记' })
  expect(within(table).getByText('ancestor-gone')).toBeTruthy()
  expect(within(table).getByText('基础资产')).toBeTruthy()
  expect(within(table).getByText('设备')).toBeTruthy()
  expect(within(table).queryByRole('button')).toBeNull()
  expect(within(table).queryByRole('textbox')).toBeNull()
  const detached = inheritSchema(inherited)
  expect(detached.inheritedDroppedFields).toBeUndefined()
  expect(detached.droppedFieldIds).toBeUndefined()
  expect(parent.definition.schema!.inheritedDroppedFields).toEqual([{ fieldId: 'ancestor-gone', inheritedFrom: 'ancestor' }])
})
