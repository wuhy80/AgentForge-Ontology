import { expect, it } from 'vitest'
import { temporalTime, linkValidity } from './temporal'
import { compileQuery, newGroup } from './query'
import { queryToEditor, queryToSQL } from './ontologySql'

it('规范时间时保留微秒并验证日期、时区及左闭右开区间', () => {
  expect(temporalTime('2026-12-13T00:00:00.123456+08:00')).toBe('2026-12-12T16:00:00.123456Z')
  expect(linkValidity('2026-12-13T00:00:00+08:00', '')).toEqual({ validFrom: '2026-12-12T16:00:00.000000Z' })
  for (const value of ['2026-02-30T00:00:00Z', '2026-12-13T00:00:00', '2026-12-13T00:00:00.1234567Z', '2026-12-13T00:00:00+24:00']) expect(() => temporalTime(value)).toThrow()
  expect(() => linkValidity('2026-12-13T00:00:00Z', '2026-12-13T00:00:00Z')).toThrow(/早于/)
})

it('可视化计划保留指定时点，文本转换拒绝静默丢失', () => {
  const fields = [{ id: 'title', name: '标题', dataType: 'string' as const, filterable: true, sortable: true }]
  const model = { schemaId: 'notes', name: '笔记', categoryId: 'knowledge', category: '知识库', fields }
  const query = compileQuery('notes', fields, { asOf: '2026-12-13T08:00:00+08:00', select: ['title'], filter: newGroup(), sort: '', direction: 'asc', limit: '25' })
  expect(query.asOf).toBe('2026-12-13T00:00:00.000000Z')
  expect(queryToEditor(query, model).asOf).toBe(query.asOf)
  expect(() => queryToSQL(query, model)).toThrow(/指定关系时点/)
})
