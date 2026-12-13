import { describe, expect, it } from 'vitest'
import type { Expression, Property } from '../../lib/types'
import { validateRelationCalculation, type RelationCalculation } from './relation-calculation'

const fields: Property[] = [
  { id: 'amount', name: '金额', dataType: 'decimal', precision: 21, scale: 3 },
  { id: 'state', name: '状态', dataType: 'string', enumId: 'enum', enumValues: [{ code: 'old', label: '历史', deprecated: true }] },
  { id: 'old', name: '旧字段', dataType: 'string', deprecated: true },
  { id: 'secret', name: '派生值', dataType: 'decimal', calculation: { strategy: 'virtual', expression: { op: 'add', args: [] } } },
]
function calculation(op: RelationCalculation['expression']['op'] = 'avg', where?: Expression): RelationCalculation {
  return { strategy: 'virtual', expression: { op, args: [], relation: { linkId: 'link', direction: 'in', neighborSchemaId: 'other', ...(op !== 'count' && { fieldId: 'amount' }), where } } }
}

describe('条件关系汇总校验', () => {
  it.each([null, undefined])('兼容公开协议中未设置的 args：%s', args => {
    const value = JSON.parse(JSON.stringify({ ...calculation('count'), expression: { ...calculation('count').expression, args } })) as RelationCalculation
    expect(validateRelationCalculation(value, fields)).toBeUndefined()
  })
  it.each(['count', 'sum', 'avg', 'min', 'max'] as const)('%s 接受现有声明并保留精确比较值', op => {
    const value = calculation(op, { op: 'gt', field: 'amount', value: '9007199254740993.001' })
    expect(validateRelationCalculation(value, fields)).toBeUndefined()
    expect(value.expression.relation!.where!.value).toBe('9007199254740993.001')
  })
  it('支持历史枚举代码与空值判断，拒绝失效字段和错误精度', () => {
    expect(validateRelationCalculation(calculation('avg', { op: 'in', field: 'state', value: ['old'] }), fields)).toBeUndefined()
    expect(validateRelationCalculation(calculation('count', { op: 'isNull', field: 'amount' }), fields)).toBeUndefined()
    for (const field of ['old', 'secret', 'missing']) expect(validateRelationCalculation(calculation('avg', { op: 'eq', field, value: '1' }), fields)).toMatch(/标量/)
    expect(validateRelationCalculation(calculation('avg', { op: 'eq', field: 'amount', value: '1.0001' }), fields)).toMatch(/精度/)
    expect(validateRelationCalculation(calculation('avg', { op: 'eq', field: 'amount', value: 9007199254740993 }), fields)).toMatch(/类型/)
  })
  it('在没有对端目录的保存校验中拒绝外部值、空组、超长集合及过深条件', () => {
    expect(validateRelationCalculation(calculation('avg', { op: 'eq', field: 'amount', parameter: 'input', value: '1' }))).toMatch(/固定值/)
    expect(validateRelationCalculation(calculation('avg', { op: 'and', args: [] }))).toMatch(/结构/)
    expect(validateRelationCalculation(calculation('avg', { op: 'in', field: 'amount', value: Array(21).fill('1') }))).toMatch(/20/)
    let condition: Expression = { op: 'eq', field: 'amount', value: '1' }
    for (let index = 0; index < 5; index++) condition = { op: 'not', args: [condition] }
    expect(validateRelationCalculation(calculation('avg', condition))).toMatch(/嵌套/)
    expect(validateRelationCalculation(calculation('avg', { op: 'and', args: Array(64).fill({ op: 'eq', field: 'amount', value: '1' }) }))).toMatch(/64/)
  })
  it('拒绝计数输入、未选择数值输入以及同步存储', () => {
    const count = calculation('count'); count.expression.relation!.fieldId = 'amount'
    expect(validateRelationCalculation(count)).toMatch(/计数/)
    const sum = calculation('sum'); delete sum.expression.relation!.fieldId
    expect(validateRelationCalculation(sum)).toMatch(/数值/)
    sum.strategy = 'stored_sync'; expect(validateRelationCalculation(sum)).toMatch(/读取时/)
  })
})
