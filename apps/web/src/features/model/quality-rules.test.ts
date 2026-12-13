import { expect, it } from 'vitest'
import type { Schema } from '../../lib/types'
import { validateQualityRules } from './quality-rules'

const base: Schema = { mode: 'schema_2_db', storageLayout: 'single', properties: [
  { id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 3 },
  { id: 'body', name: '正文', dataType: 'longtext' },
  { id: 'old', name: '旧字段', dataType: 'string', deprecated: true },
] }
it('保留大数精度并拒绝超精度、退役字段及重复规则名称', () => {
  const rule = { id: 'rule', name: '金额范围', kind: 'assertion' as const, condition: { op: 'gte', field: 'amount', value: '9007199254740993.001' } }
  expect(validateQualityRules({ ...base, qualityRules: [rule] })).toBeUndefined()
  expect(validateQualityRules({ ...base, qualityRules: [{ ...rule, condition: { ...rule.condition, value: '0.0001' } }] })).toMatch(/精度/)
  expect(validateQualityRules({ ...base, qualityRules: [{ ...rule, condition: { op: 'isNotNull', field: 'old' } }] })).toMatch(/字段/)
  expect(validateQualityRules({ ...base, qualityRules: [rule, { ...rule, id: 'another' }] })).toMatch(/名称/)
})
it('重复检查只接受受支持的不同字段且不冒充写入唯一约束', () => {
  const rule = { id: 'rule', name: '重复金额', kind: 'duplicate' as const, fieldIds: ['amount'] }
  expect(validateQualityRules({ ...base, qualityRules: [rule] })).toBeUndefined()
  for (const invalid of [{ ...rule, enforce: true }, { ...rule, fieldIds: ['body'] }, { ...rule, fieldIds: ['amount', 'amount'] }]) {
    expect(validateQualityRules({ ...base, qualityRules: [invalid] })).toMatch(/重复检查/)
  }
})
