import { expect, it } from 'vitest'
import type { QueryContextModel } from '../../lib/types'
import { compileQuery, newGroup } from './query'
import { queryToEditor, queryToSQL } from './ontologySql'
import { assertVisualBindings } from './visualRows'

it('子类型查询标记保持到编译、加载和绑定复核，不静默转为精确查询', () => {
  const model: QueryContextModel = { schemaId: 'root', categoryId: 'c', category: '业务', name: '设备', fields: [{ id: 'name', name: '名称', dataType: 'string', filterable: true, sortable: true }] }
  const editor = { filter: newGroup(), select: ['name'], sort: '', direction: 'asc' as const, limit: '25', includeSubtypes: true }
  const query = compileQuery('root', model.fields, editor)
  expect(query.includeSubtypes).toBe(true)
  expect(queryToEditor(query, model).includeSubtypes).toBe(true)
  expect(() => queryToSQL(query, model)).toThrow(/子类型/)
  expect(() => assertVisualBindings(query, { ...query, includeSubtypes: undefined })).toThrow(/绑定/)
  expect(() => compileQuery('root', model.fields, { ...editor, relation: { linkId: 'l', direction: 'out', operator: 'exists' } })).toThrow(/子类型/)
})
