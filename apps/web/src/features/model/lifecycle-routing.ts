import type { Expression, LifecycleRouting, Schema } from '../../lib/types'
import { parseFieldValue } from '../query/query'

export function validateRouting(schema: Schema): string | undefined {
  const lifecycle = schema.lifecycle
  if (!lifecycle) return
  const moves = lifecycle.transitions ?? []
  const depths = new Map<string, number>(), visiting = new Set<string>()
  for (const stage of lifecycle.stages) {
    const route = stage.routing
    if (!route) continue
    if (stage.id === lifecycle.initialStageId || stage.approval || stage.computeFunctionId || stage.notifyAccountIds?.length) return '条件分支阶段不能作为初始阶段，也不能配置审批、计算或通知。'
    if (!route.branches.length || route.branches.length > 8) return '条件分支需要1至8个条件和一个默认流转。'
    const ids = [route.defaultTransitionId, ...route.branches.map(branch => branch.transitionId)]
    if (new Set(ids).size !== ids.length || ids.some(id => !moves.some(move => move.id === id && move.from === stage.id))) return '条件和默认分支须选择不重复的本阶段流转。'
    const error = validateRoutingPredicates(schema, route)
    if (error) return error
  }
  function depth(id: string): number {
    if (visiting.has(id)) throw new Error('连续自动分支不能循环。')
    if (depths.has(id)) return depths.get(id)!
    const route = lifecycle!.stages.find(stage => stage.id === id)?.routing
    if (!route) return 0
    visiting.add(id)
    const ids = [route.defaultTransitionId, ...route.branches.map(b => b.transitionId)]
    const result = 1 + Math.max(...moves.filter(move => ids.includes(move.id)).map(move => depth(move.to)))
    visiting.delete(id); depths.set(id, result)
    if (result > 8) throw new Error('连续自动分支最多8层。')
    return result
  }
  try { for (const stage of lifecycle.stages) depth(stage.id) } catch (error) { return (error as Error).message }
}

export function validateRoutingPredicates(schema: Schema, route: LifecycleRouting): string | undefined {
  let count = 0
  function visit(expression: Expression, depth: number) {
    if (++count > 64 || depth > 4) throw new Error('分支条件超过64个节点或4层嵌套。')
    if (expression.parameter || expression.valueRef) throw new Error('分支条件只允许固定值。')
    if (['and', 'or', 'not'].includes(expression.op)) {
      if (expression.field || expression.value !== undefined || !expression.args?.length || expression.op === 'not' && expression.args.length !== 1) throw new Error('条件组结构不合法。')
      expression.args.forEach(child => visit(child, depth + 1)); return
    }
    const field = schema.properties.find(item => item.id === expression.field && !item.calculation && !item.fileKind && !['longtext', 'file', 'image'].includes(item.dataType))
    if (!field || expression.args?.length) throw new Error('分支条件须选择现有的存储标量字段。')
    if (['isNull', 'isNotNull'].includes(expression.op)) {
      if (expression.value !== undefined) throw new Error('空值判断无需比较值。')
      return
    }
    const operators = field.dataType === 'boolean' || field.enumId ? ['eq', 'ne', 'in', 'notIn'] : ['eq', 'ne', 'lt', 'lte', 'gt', 'gte', 'in', 'notIn']
    if (!operators.includes(expression.op)) throw new Error('该字段不支持此分支运算符。')
    const values = ['in', 'notIn'].includes(expression.op) ? expression.value : [expression.value]
    if (!Array.isArray(values) || !values.length || values.length > 20) throw new Error('集合需要1至20个值。')
    values.forEach(value => {
      if (value === null || value === undefined || typeof value !== (field.dataType === 'boolean' ? 'boolean' : 'string')) throw new Error('比较值类型不正确。')
      parseFieldValue(field, String(value))
      if (field.enumId && field.enumValues && !field.enumValues.some(item => item.code === value)) throw new Error('请选择已定义的枚举值。')
    })
  }
  try { route.branches.forEach(branch => visit(branch.when, 0)) } catch (error) { return (error as Error).message }
}
