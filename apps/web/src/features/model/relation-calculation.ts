import type { Property } from '../../lib/types'
import { scalarConditionFields, validateScalarConditions } from './scalar-condition'

export type RelationCalculation = NonNullable<Property['calculation']>

export function validateRelationCalculation(calculation: RelationCalculation, fields?: Property[]): string | undefined {
  const expression = calculation.expression, relation = expression.relation
  if (!relation) return
  if (calculation.strategy !== 'virtual' || expression.args?.length || !['count', 'sum', 'avg', 'min', 'max'].includes(expression.op)) return '跨关系汇总需要读取时计算及有效的汇总运算。'
  if (!relation.linkId || !relation.neighborSchemaId || !['out', 'in'].includes(relation.direction)) return '请选择托管关系。'
  if (expression.op === 'count' ? !!relation.fieldId : !relation.fieldId) return '计数无需数值属性，其他汇总须选择对端数值属性。'
  if (fields && relation.fieldId && !fields.some(field => field.id === relation.fieldId && !field.deprecated && !field.calculation && ['decimal', 'int64'].includes(field.dataType))) return '请重新选择可用的对端数值属性。'
  if (relation.where) return validateScalarConditions(fields && scalarConditionFields(fields, true), [relation.where], '汇总条件')
}
