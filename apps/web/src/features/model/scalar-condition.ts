import type { Expression, Property } from '../../lib/types'
import { parseFieldValue } from '../query/query'

export function scalarConditionFields(fields: Property[], rejectDeprecated = false): Property[] {
  return fields.filter(item => item.id && !item.calculation && !item.fileKind &&
    !['longtext', 'file', 'image'].includes(item.dataType) && (!rejectDeprecated || !item.deprecated))
}

// A missing catalog still permits structural validation before saving a draft.
// The editor validates values against the current neighbor catalog as well.
export function validateScalarConditions(fields: Property[] | undefined, expressions: Expression[], title = '分支条件'): string | undefined {
  let count = 0
  function visit(expression: Expression, depth: number) {
    if (++count > 64 || depth > 4) throw new Error(`${title}超过64个节点或4层嵌套。`)
    if (expression.parameter || expression.valueRef) throw new Error(`${title}只允许固定值。`)
    if (['and', 'or', 'not'].includes(expression.op)) {
      if (expression.field || expression.value !== undefined || !expression.args?.length || expression.op === 'not' && expression.args.length !== 1) throw new Error('条件组结构不合法。')
      expression.args.forEach(child => visit(child, depth + 1)); return
    }
    const field = fields?.find(item => item.id === expression.field)
    if (!expression.field || expression.field.length > 128 || expression.args?.length || fields && !field) throw new Error(`${title}须选择现有的存储标量字段。`)
    if (['isNull', 'isNotNull'].includes(expression.op)) {
      if (expression.value !== undefined) throw new Error('空值判断无需比较值。')
      return
    }
    const operators = field?.dataType === 'boolean' || field?.enumId ? ['eq', 'ne', 'in', 'notIn'] : ['eq', 'ne', 'lt', 'lte', 'gt', 'gte', 'in', 'notIn']
    if (!operators.includes(expression.op)) throw new Error(`该字段不支持此${title}运算符。`)
    const values = ['in', 'notIn'].includes(expression.op) ? expression.value : [expression.value]
    if (!Array.isArray(values) || !values.length || values.length > 20) throw new Error('集合需要1至20个值。')
    values.forEach(value => {
      if (value === null || value === undefined || (field ? typeof value !== (field.dataType === 'boolean' ? 'boolean' : 'string') : !['boolean', 'string'].includes(typeof value))) throw new Error('比较值类型不正确。')
      if (field) {
        parseFieldValue(field, String(value))
        if (field.enumId && field.enumValues && !field.enumValues.some(item => item.code === value)) throw new Error('请选择已定义的枚举值。')
      }
    })
  }
  try { expressions.forEach(expression => visit(expression, 0)) } catch (error) { return (error as Error).message }
}
