import { expect, it } from 'vitest'
import type { ImportPreview } from '../../lib/types'
import { chunkPreparedImports, importCellValue, initialImportColumns, prepareImportValues, type ImportColumn } from './import-preview'

const preview: ImportPreview = { schemaId: 'model', schemaEtag: 'model-etag', sheetName: '原始表', sheetNames: ['原始表'], headers: ['编码', '金额', '未识别'],
  fields: [{ id: 'code', name: '编码', dataType: 'string', required: true }, { id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 3, nullable: true }],
  rows: [{ rowNumber: 2, cells: ['00123', '9007199254740993.001', '备注'] }, { rowNumber: 4, cells: ['SECOND', '', ''] }], issues: [] }
it('要求显式列映射，保留原始行号、精确数值以及空值语义', () => {
  const columns = initialImportColumns(preview)
  expect(prepareImportValues(preview, columns, '文件1').issues[0]).toMatchObject({ rowNumber: 1, column: 3, code: 'unbound_column' })
  columns[2] = { ignored: true }; columns[1].blank = 'null'
  const checked = prepareImportValues(preview, columns, '文件1')
  expect(checked.issues).toEqual([])
  expect(checked.prepared.rows[0]).toMatchObject({ clientKey: '文件1-row-2', values: { code: '00123', amount: '9007199254740993.001' } })
  expect(checked.prepared.rows[1].values.amount).toBeNull()
  columns[1].blank = 'omit'
  expect(prepareImportValues(preview, columns, 'f').prepared.rows[1].values).not.toHaveProperty('amount')
})
it('科学记数法不经过浮点，修正块保持原有记录键', () => {
  const amount = preview.fields[1]
  expect(importCellValue(amount, '9.007199254740993001e15')).toBe('9007199254740993.001')
  expect(() => importCellValue(amount, '1e999')).toThrow(/超出/)
  const columns = initialImportColumns(preview); columns[2] = { ignored: true }
  expect(prepareImportValues(preview, columns, 'file', ['old-row-1', 'old-row-2']).prepared.rows.map(row => row.clientKey)).toEqual(['old-row-1', 'old-row-2'])
  expect(prepareImportValues(preview, columns, 'file', ['wrong-count']).issues).toEqual(expect.arrayContaining([expect.objectContaining({ code: 'repair_count' })]))
})
it('按对象和关系总数切块，保持同一行的关联与对象在一起', () => {
  const row = prepareImportValues(preview, [{ fieldId: 'code' }, { ignored: true }, { ignored: true }], 'file').prepared.rows[0]
  const file = { rows: Array.from({ length: 60 }, (_, i) => ({ ...row, clientKey: `r${i}` })), links: Array.from({ length: 60 }, (_, i) => [{ linkId: 'link', clientKey: `l${i}`, source: { clientKey: `r${i}` }, target: { id: 'target' } }]), sourceRows: [] }
  const plan = chunkPreparedImports([file])
  expect(plan.chunks.map(chunk => chunk.length)).toEqual([50, 10])
  expect(plan.links.map(chunk => chunk.length)).toEqual([50, 10])
  expect(plan.links[1][0].source.clientKey).toBe(plan.chunks[1][0].clientKey)
})

it('按关联列分别核对时间，保留微秒并定位空值、逆序和无对应边的时间', () => {
  const file = { ...preview, headers: ['编码', '客户', '生效', '失效'], rows: [
    { rowNumber: 2, cells: ['A', '客户甲', '2026-12-17T08:00:00.000001+08:00', '2026-12-17T00:00:00.000002Z'] },
    { rowNumber: 4, cells: ['B', '客户乙', '', ''] },
    { rowNumber: 5, cells: ['C', '客户丙', '2026-12-17T00:00:00Z', '2026-12-16T00:00:00Z'] },
    { rowNumber: 8, cells: ['D', '', '2026-12-17T00:00:00Z', ''] },
    { rowNumber: 9, cells: ['E', '客户丁', '2026-12-17T00:00:00Z', ''] },
    { rowNumber: 10, cells: ['F', '客户戊', '46373', ''] },
  ] }
  const columns: ImportColumn[] = [{ fieldId: 'code' }, { link: { id: 'link', direction: 'out', targetSchemaId: 'customer', temporal: true, field: preview.fields[0] } },
    { validity: { linkColumn: 1, bound: 'validFrom' } }, { validity: { linkColumn: 1, bound: 'validTo' } }]
  const result = prepareImportValues(file, columns, '文件1')
  expect(result.issues.map(({ rowNumber, column }) => [rowNumber, column])).toEqual([[4, 3], [5, 4], [8, 3], [10, 3]])
  expect(result.validities[0][1]).toEqual({ validFrom: '2026-12-17T00:00:00.000001Z', validTo: '2026-12-17T00:00:00.000002Z' })
  expect(result.validities[4][1]).toEqual({ validFrom: '2026-12-17T00:00:00.000000Z' })
  columns[3] = { validity: { linkColumn: 1, bound: 'validFrom' } }
  expect(prepareImportValues(file, columns, '文件1').issues[0]).toMatchObject({ rowNumber: 1, column: 4, code: 'invalid_time_column' })
})
