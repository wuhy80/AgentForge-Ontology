import type { CSVImportRow, ImportLinkCreate, ImportPreview, ImportPreviewIssue, JsonValue, Property } from '../../lib/types'
import { parseFieldValue } from './query'

export type ImportColumn = { fieldId?: string; ignored?: boolean; link?: { id: string; targetSchemaId: string; direction: 'in' | 'out'; field?: Property }; blank?: 'omit' | 'null' | 'empty' }
export type PreparedImport = { rows: CSVImportRow[]; links: ImportLinkCreate[][]; sourceRows: number[] }
export function initialImportColumns(preview: ImportPreview): ImportColumn[] {
  return preview.headers.map(header => ({ fieldId: preview.fields.find(field => field.id === header || field.name === header)?.id }))
}

// Expand Excel's scientific text by moving its decimal point, never through a
// JavaScript number. Exponents remain bounded before allocating output text.
export function importCellValue(field: Property, text: string): JsonValue {
  if (['decimal', 'int64'].includes(field.dataType) && /e/i.test(text)) {
    const match = /^(-?)(\d+)(?:\.(\d*))?[eE]([+-]?\d{1,3})$/.exec(text)
    if (!match || Math.abs(Number(match[4])) > 100) throw new Error(`${field.name}：科学记数值超出支持范围`)
    const digits = match[2] + (match[3] ?? ''), point = match[2].length + Number(match[4])
    const expanded = point <= 0 ? `0.${'0'.repeat(-point)}${digits}` : point >= digits.length ? digits + '0'.repeat(point - digits.length) : `${digits.slice(0, point)}.${digits.slice(point)}`
    text = match[1] + expanded.replace(/^0+(?=\d)/, '')
    if (field.dataType === 'int64') text = text.replace(/\.0+$/, '')
  }
  const value = parseFieldValue(field, text)
  if (field.enumValues && !field.enumValues.some(item => item.code === value && !item.deprecated)) throw new Error(`${field.name}：请选择当前有效的枚举编码`)
  return value
}

export function prepareImportValues(preview: ImportPreview, columns: ImportColumn[], prefix: string, clientKeys?: string[]): { prepared: PreparedImport; issues: ImportPreviewIssue[] } {
  const issues: ImportPreviewIssue[] = [...preview.issues]
  const used = new Set<string>()
  columns.forEach((column, index) => {
    if (!column.fieldId && !column.link && !column.ignored) issues.push({ rowNumber: 1, column: index + 1, code: 'unbound_column', message: '请选择字段、关联或明确忽略此列' })
    if (column.fieldId && used.has(column.fieldId)) issues.push({ rowNumber: 1, column: index + 1, code: 'duplicate_field', message: '同一字段不能重复绑定' })
    if (column.fieldId) used.add(column.fieldId)
    if (column.link && !column.link.field) issues.push({ rowNumber: 1, column: index + 1, code: 'missing_match_field', message: '请选择关联对象的匹配字段' })
  })
  if (clientKeys && preview.rows.length !== clientKeys.length) issues.push({ rowNumber: 1, column: 1, code: 'repair_count', message: `修正文件须保留本块全部 ${clientKeys.length} 行及其顺序` })
  const prepared: PreparedImport = { rows: [], links: [], sourceRows: preview.rows.map(row => row.rowNumber) }
  preview.rows.forEach((row, rowIndex) => {
    const values: Record<string, JsonValue> = {}
    columns.forEach((column, index) => {
      if (!column.fieldId) return
      const field = preview.fields.find(field => field.id === column.fieldId)
      if (!field) { issues.push({ rowNumber: row.rowNumber, column: index + 1, code: 'field_unavailable', message: '字段当前不可用，请重新预览' }); return }
      const text = row.cells[index] ?? ''
      try {
        if (text === '' && column.blank !== 'empty') {
          if (column.blank === 'null') { if (!field.nullable) throw new Error('此字段不允许空值'); values[field.id] = null }
        } else values[field.id] = importCellValue(field, text)
      } catch (cause) { issues.push({ rowNumber: row.rowNumber, column: index + 1, code: 'invalid_value', message: cause instanceof Error ? cause.message : '值无效' }) }
    })
    for (const field of preview.fields) if (values[field.id] === undefined && (field.required || !field.nullable) && field.default === undefined) {
      issues.push({ rowNumber: row.rowNumber, column: Math.max(1, columns.findIndex(column => column.fieldId === field.id) + 1), code: 'missing_field', message: `${field.name}：缺少必填值` })
    }
    prepared.rows.push({ schemaId: preview.schemaId, schemaEtag: preview.schemaEtag, operation: 'create', clientKey: clientKeys?.[rowIndex] ?? `${prefix}-row-${row.rowNumber}`, values })
    prepared.links.push([])
  })
  return { prepared, issues }
}

export function chunkPreparedImports(files: PreparedImport[]): { chunks: CSVImportRow[][]; links: ImportLinkCreate[][] } {
  const chunks: CSVImportRow[][] = [], links: ImportLinkCreate[][] = []
  for (const file of files) {
    let rows: CSVImportRow[] = [], edges: ImportLinkCreate[] = []
    file.rows.forEach((row, i) => {
      const attached = file.links[i] ?? []
      if (1 + attached.length > 100) throw new Error('一行的对象与关系超过100项事务预算')
      if (rows.length + edges.length + 1 + attached.length > 100) { chunks.push(rows); links.push(edges); rows = []; edges = [] }
      rows.push(row); edges.push(...attached)
    })
    if (rows.length) { chunks.push(rows); links.push(edges) }
  }
  if (!chunks.length || chunks.length > 40) throw new Error('每个导入任务需要1至40块，对象与关系按每块100项合计')
  return { chunks, links }
}
