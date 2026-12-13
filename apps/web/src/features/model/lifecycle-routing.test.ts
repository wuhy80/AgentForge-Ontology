import { describe, expect, it } from 'vitest'
import type { Schema } from '../../lib/types'
import { validateRouting } from './lifecycle-routing'

function schema(): Schema { return { mode: 'schema_2_db', storageLayout: 'single', properties: [{ id: 'amount', name: '金额', dataType: 'decimal', precision: 21, scale: 3 }], lifecycle: { initialStageId: 'start', stages: [{ id: 'start', name: '草稿' }, { id: 'route', name: '判断', routing: { branches: [{ when: { op: 'gt', field: 'amount', value: '9007199254740993.001' }, transitionId: 'high' }], defaultTransitionId: 'normal' } }, { id: 'end', name: '完成' }], transitions: [{ id: 'high', name: '大额', from: 'route', to: 'end' }, { id: 'normal', name: '普通', from: 'route', to: 'start' }] } } }
describe('条件分支校验', () => {
  it('保存精确字符串，拒绝重复流转、未知字段和循环', () => {
    const value = schema(); expect(validateRouting(value)).toBeUndefined()
    const route = value.lifecycle!.stages[1].routing!
    route.defaultTransitionId = 'high'; expect(validateRouting(value)).toMatch(/不重复/)
    route.defaultTransitionId = 'normal'; route.branches[0].when.field = 'missing'; expect(validateRouting(value)).toMatch(/标量/)
    route.branches[0].when.field = 'amount'; value.lifecycle!.transitions![0].to = 'route'; expect(validateRouting(value)).toMatch(/循环/)
  })
  it('拒绝空组、超过精度及外部值引用', () => {
    const value = schema(), route = value.lifecycle!.stages[1].routing!
    route.branches[0].when = { op: 'and', args: [] }; expect(validateRouting(value)).toMatch(/结构/)
    route.branches[0].when = { op: 'eq', field: 'amount', value: '1.1234' }; expect(validateRouting(value)).toMatch(/精度/)
    route.branches[0].when.parameter = 'name'; expect(validateRouting(value)).toMatch(/固定值/)
  })
})
