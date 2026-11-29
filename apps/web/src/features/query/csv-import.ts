import type { Property, Values } from '../../lib/types'

export function readImportRows(csv: string, fields: Property[]): Values[] {
  const source = csv.replace(/^\uFEFF/, '')
  const cell = /(?:"((?:[^"]|"")*)"|([^",\r\n]*))(,|\r\n|\r|\n|$)/y
  const table: string[][] = []
  let row: string[] = []
  while (cell.lastIndex < source.length || row.length) {
    const match = cell.exec(source)
    if (!match) throw new Error('CSV 引号或列分隔格式无效')
    row.push(match[1] === undefined ? match[2] : match[1].replace(/""/g, '"'))
    if (match[3] !== ',') {
      table.push(row)
      row = []
    }
    if (table.length > 4001) throw new Error('每个任务最多导入 4,000 行')
  }
  const [headers, ...rows] = table
  if (!headers || rows.length === 0) throw new Error('CSV 需要表头和至少一行数据')
  const columns = headers.map((header) => {
    const field = fields.find((field) => field.name === header || field.id === header)
    if (!field || field.readOnly || field.calculation) throw new Error(`无法导入列「${header}」`)
    return field
  })
  if (new Set(columns.map(({ id }) => id)).size !== columns.length) throw new Error('CSV 表头包含重复字段')
  return rows.map((values, index) => {
    if (values.length !== columns.length) throw new Error(`第 ${index + 2} 行的列数与表头不一致`)
    return Object.fromEntries(columns.flatMap<[string, string | boolean]>(({ id, dataType }, column) => {
      const value = values[column]
      if (!value.length) return []
      if (dataType !== 'boolean') return [[id, value]]
      if (value !== 'true' && value !== 'false') throw new Error(`第 ${index + 2} 行的布尔值须为 true 或 false`)
      return [[id, value === 'true']]
    }))
  })
}
