import { expect, it } from 'vitest'
import type { DefinitionRecord, SchemaBundleSuggestion } from '../../lib/types'
import { newDefinition, validateDefinition } from './model-helpers'
import { bundleEntries, isSchemaBundle } from './schema-bundle'

const bundle: SchemaBundleSuggestion = {
  enums: [{ name: '借阅状态', items: [{ code: 'available', label: '可借' }] }],
  schemas: [
    { name: '图书', properties: [
      { name: '状态', dataType: 'string', required: true, enumName: '借阅状态' },
      { name: '价格', dataType: 'decimal', required: false },
    ] },
    { name: '读者', properties: [{ name: '姓名', dataType: 'string', required: true }] },
  ],
  links: [{ name: '借阅', sourceName: '读者', targetName: '图书', cardinality: '1:N' }],
}
const form = newDefinition('schema', 'category', 'group')

function record(name: string, id: string, kind: 'enum' | 'schema' = 'schema'): DefinitionRecord {
  return {
    definition: { ...newDefinition(kind, 'category', 'otherGroup'), name, id, tenantId: 'tenant' },
    status: 'active', etag: 'fixture',
  }
}

it('先填枚举和独立对象，未发布依赖阻断填入，不分配标识', () => {
  expect(isSchemaBundle(bundle)).toBe(true)
  const [state, book, reader, link] = bundleEntries(bundle, form, [], 'tenant')
  expect(state.definition).toEqual({
    ...newDefinition('enum', 'category', 'group'), name: '借阅状态',
    enum: { values: [{ code: 'available', label: '可借', deprecated: false }] },
  })
  expect(book.definition).toBeUndefined()
  expect(book.issue).toContain('借阅状态')
  expect(reader.definition?.schema?.properties).toEqual([{ id: '', name: '姓名', dataType: 'string', required: true, nullable: false }])
  expect(link.definition).toBeUndefined()
  expect(link.issue).toContain('读者')
  expect(form).toEqual(newDefinition('schema', 'category', 'group'))
})

it('复用当前态稳定 ID，草稿和重复的当前目录条目不替代当前态', () => {
  const state = record('借阅状态', 'enum-id', 'enum')
  state.definition.enum = { values: [{ code: 'available', label: '可借' }, { code: 'out', label: '借出' }] }
  const [existing, book] = bundleEntries(bundle, form, [{ ...state, status: 'draft' }, state, state], 'tenant')
  expect(existing.issue).toContain('同名')
  expect(book.definition?.schema?.properties).toEqual([
    { id: '', name: '状态', dataType: 'string', required: true, nullable: false, enumId: 'enum-id' },
    { id: '', name: '价格', dataType: 'decimal', required: false, nullable: true, precision: 18, scale: 2 },
  ])
  expect(validateDefinition(book.definition!)).toBeUndefined()
  const link = bundleEntries(bundle, form, [record('图书', 'b'), record('读者', 'r')], 'tenant')[3]
  expect(link.definition?.link).toEqual({
    sourceSchemaId: 'r', targetSchemaId: 'b', cardinality: '1:N',
    forwardName: '借阅', reverseName: '借阅（反向）', onDelete: 'restrict',
  })
  expect(validateDefinition(link.definition!)).toBeUndefined()
})

it('冲突、未生效、错误类型和跨租户或分类的同名定义均不得作为依赖', () => {
  const state = record('借阅状态', 'enum-id', 'enum')
  for (const records of [
    [{ ...state, status: 'draft' }], [{ ...state, status: 'disabled' }],
    [record('借阅状态', 'wrong-kind')], [state, record('借阅状态', 'duplicate', 'enum')],
    [{ ...state, definition: { ...state.definition, categoryId: 'another' } }],
    [{ ...state, definition: { ...state.definition, tenantId: 'another' } }],
  ]) {
    const book = bundleEntries(bundle, form, records, 'tenant')[1]
    expect(book.definition).toBeUndefined()
    expect(book.issue).toContain('借阅状态')
  }
})

it('同名枚举的编码、标签或停用状态不匹配时不绑定', () => {
  const state = record('借阅状态', 'enum-id', 'enum')
  for (const value of [
    { code: 'available', label: '不可借' },
    { code: 'other', label: '可借' },
    { code: 'available', label: '可借', deprecated: true },
  ]) {
    state.definition.enum = { values: [value] }
    const book = bundleEntries(bundle, form, [state], 'tenant')[1]
    expect(book.definition).toBeUndefined()
    expect(book.issue).toContain('编码或标签')
  }
})

it('拒绝覆盖未保存输入或已保存定义', () => {
  for (const current of [{ ...form, name: '已编辑' }, { ...form, id: 'saved' }, { ...form, description: '说明' }]) {
    expect(bundleEntries(bundle, current, [], 'tenant').every(entry => entry.issue && !entry.definition)).toBe(true)
  }
})

it('拒绝缺少集合、重复、预算超限、未知类型和无效引用', () => {
  const { schemas, enums, links } = bundle
  for (const value of [
    null, {}, { schemas, enums }, { ...bundle, schemas: [] }, { ...bundle, links: [null] },
    { ...bundle, enums: [{ ...enums[0], items: [null] }] },
    { ...bundle, enums: [{ ...enums[0], items: [{ code: '一'.repeat(43), label: '状态' }] }] },
    { ...bundle, enums: [{ ...enums[0], items: [{ code: 'a', label: '状态' }, { code: 'b', label: '状态' }] }] },
    { ...bundle, links: [{ ...links[0], name: '图书' }] },
    { ...bundle, links: [{ ...links[0], sourceName: '未知' }] },
    { ...bundle, links: [{ ...links[0], cardinality: 'unknown' }] },
    { ...bundle, schemas: Array.from({ length: 7 }, (_, i) => ({ ...schemas[1], name: '模型' + i })), links: [] },
    ...[{ enumName: '外部' }, { dataType: 'uuid' }, { dataType: 'int64' }, { required: 'false' }].map(patch =>
      ({ ...bundle, schemas: [{ ...schemas[0], properties: [{ ...schemas[0].properties[0], ...patch }] }, schemas[1]] })),
  ]) expect(isSchemaBundle(value)).toBe(false)
})
