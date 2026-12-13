import type { CalculationRelation, CalculationRelationStep, Property } from '../../lib/types'
import { scalarConditionFields, validateScalarConditions } from './scalar-condition'

export type RelationCalculation = NonNullable<Property['calculation']>

export function relationCalculationSteps(relation: CalculationRelation): CalculationRelationStep[] {
  if (relation.path) return relation.path
  return [{ linkId: relation.linkId ?? '', direction: relation.direction ?? 'out', neighborSchemaId: relation.neighborSchemaId ?? '', ...(relation.where && { where: relation.where }) }]
}

export function relationCalculationPath(steps: CalculationRelationStep[], fieldId?: string): CalculationRelation {
  return steps.length === 1 ? { ...steps[0], ...(fieldId && { fieldId }) } : { path: steps, ...(fieldId && { fieldId }) }
}

export function validateRelationCalculation(calculation: RelationCalculation, fields?: Property[], pathFields?: (Property[] | undefined)[]): string | undefined {
  const expression = calculation.expression, relation = expression.relation
  if (!relation) return
  if (calculation.strategy !== 'virtual' || expression.args?.length || !['count', 'sum', 'avg', 'min', 'max'].includes(expression.op)) return '跨关系汇总需要读取时计算及有效的汇总运算。'
  if (relation.path && (relation.path.length < 2 || relation.path.length > 4 || relation.linkId || relation.direction || relation.neighborSchemaId || relation.where)) return '多跳汇总需要2至4层完整路径，不能同时填写单跳关系。'
  const steps = relationCalculationSteps(relation)
  for (const [index, step] of steps.entries()) {
    if (!step.linkId || !step.neighborSchemaId || !['out', 'in'].includes(step.direction)) return steps.length === 1 ? '请选择托管关系。' : `请选择第${index + 1}层托管关系。`
    const catalog = pathFields?.[index] ?? (index === steps.length - 1 ? fields : undefined)
    if (step.where) {
      const error = validateScalarConditions(catalog && scalarConditionFields(catalog, true), [step.where], steps.length === 1 ? '汇总条件' : `第${index + 1}层汇总条件`)
      if (error) return error
    }
  }
  if (expression.op === 'count' ? !!relation.fieldId : !relation.fieldId) return '计数无需数值属性，其他汇总须选择对端数值属性。'
  if (fields && relation.fieldId && !fields.some(field => field.id === relation.fieldId && !field.deprecated && !field.calculation && ['decimal', 'int64'].includes(field.dataType))) return '请重新选择可用的对端数值属性。'
}
