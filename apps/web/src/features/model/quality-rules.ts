import type { Schema } from '../../lib/types'
import { scalarConditionFields, validateScalarConditions } from './scalar-condition'

export const MAX_QUALITY_RULES = 20

export function validateQualityRules(schema: Schema): string | undefined {
  const rules = schema.qualityRules ?? []
  if (rules.length > MAX_QUALITY_RULES) return `数据质量规则最多${MAX_QUALITY_RULES}条。`
  const names = new Set<string>(), ids = new Set<string>()
  const fields = scalarConditionFields(schema.properties, true)
  for (const rule of rules) {
    if (!rule.id || ids.has(rule.id)) return '数据质量规则的标识不能为空或重复。'
    ids.add(rule.id)
    const name = rule.name.trim().normalize('NFC').toLocaleLowerCase()
    if (!name || Array.from(rule.name.trim()).length > 64 || names.has(name)) return '数据质量规则名称须为1至64个字符且不能重复。'
    names.add(name)
    if (rule.kind === 'assertion') {
      if (!rule.condition || rule.fieldIds?.length) return '数据质量条件规则必须配置有效条件。'
    } else if (rule.kind === 'duplicate') {
      if (rule.condition || rule.enforce || !rule.fieldIds?.length || rule.fieldIds.length > 4 || new Set(rule.fieldIds).size !== rule.fieldIds.length ||
        rule.fieldIds.some(id => !fields.some(field => field.id === id && field.dataType !== 'text'))) return '重复检查须选择1至4个不同的普通标量字段。'
    } else return '数据质量规则类型不支持。'
  }
  return validateScalarConditions(fields, rules.filter(rule => rule.kind === 'assertion').map(rule => rule.condition!), '数据质量条件')
}
