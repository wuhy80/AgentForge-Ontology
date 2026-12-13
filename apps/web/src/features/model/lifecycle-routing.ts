import type { LifecycleRouting, Schema } from '../../lib/types'
import { scalarConditionFields, validateScalarConditions } from './scalar-condition'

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
  return validateScalarConditions(scalarConditionFields(schema.properties), route.branches.map(branch => branch.when))
}
