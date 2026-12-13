import { Plus, Trash2 } from 'lucide-react'
import type { DataQualityRule, Schema } from '../../lib/types'
import { initialScalarCondition, ScalarConditionEditor } from './ScalarConditionEditor'
import { scalarConditionFields } from './scalar-condition'
import { MAX_QUALITY_RULES, validateQualityRules } from './quality-rules'

export function SchemaQualityEditor({ schema, disabled, available, onChange }: {
  schema: Schema; disabled: boolean; available: boolean; onChange: (schema: Schema) => void
}) {
  const rules = schema.qualityRules ?? [], fields = scalarConditionFields(schema.properties, true)
  const error = validateQualityRules(schema)
  const update = (index: number, rule: DataQualityRule) => onChange({ ...schema, qualityRules: rules.map((old, i) => i === index ? rule : old) })
  return <section aria-label="数据质量规则" className="model-quality-editor">
    <div className="model-section-heading"><div><h3>数据质量规则</h3><p className="muted">规则随模型发布。条件为真表示有效；重复检查核对组合值，写入唯一性仍由唯一索引保证。</p></div>
      <button className="button subtle" type="button" disabled={disabled || !available || rules.length >= MAX_QUALITY_RULES || !fields.length} onClick={() => onChange({ ...schema, qualityRules: [...rules, { id: crypto.randomUUID(), name: `质量规则${rules.length + 1}`, kind: 'assertion', condition: initialScalarCondition(fields) }] })}><Plus size={15} />添加质量规则</button></div>
    {!available && <p className="notice">当前 Metadata 服务未提供质量规则编辑能力。</p>}
    {!fields.length && <p className="muted">请先保存普通属性，取得稳定字段标识后再配置规则。</p>}
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    {!rules.length && <div className="model-inline-empty">尚未配置数据质量规则。</div>}
    {rules.map((rule, index) => <fieldset key={rule.id} className="model-quality-rule" disabled={disabled || !available}>
      <legend>规则 {index + 1}</legend>
      <div className="model-quality-rule-heading">
        <label className="field">规则名称<input aria-label={`质量规则${index + 1}名称`} maxLength={64} value={rule.name} onChange={event => update(index, { ...rule, name: event.target.value })} /></label>
        <label className="field">检查方式<select aria-label={`质量规则${index + 1}类型`} value={rule.kind} onChange={event => update(index, { id: rule.id, name: rule.name, kind: event.target.value as DataQualityRule['kind'], ...(event.target.value === 'assertion' ? { condition: initialScalarCondition(fields) } : { fieldIds: fields.filter(field => field.dataType !== 'text').slice(0, 1).map(field => field.id) }) })}><option value="assertion">条件校验</option><option value="duplicate">重复检查</option></select></label>
        <button className="button subtle model-icon-button" type="button" aria-label={`删除质量规则${index + 1}`} onClick={() => onChange({ ...schema, qualityRules: rules.filter((_, i) => i !== index) })}><Trash2 size={16} /></button>
      </div>
      {rule.kind === 'assertion' && <>
        <ScalarConditionEditor value={rule.condition ?? initialScalarCondition(fields)} fields={fields} disabled={disabled || !available} label={`质量规则${index + 1}`} onChange={condition => update(index, { ...rule, condition })} />
        <label className="model-checkbox"><input type="checkbox" aria-label={`质量规则${index + 1}写入校验`} checked={!!rule.enforce} onChange={event => update(index, { ...rule, enforce: event.target.checked })} />写入时阻止不满足条件的记录</label>
        {rule.enforce && <p className="muted">发布后新建和修改立即校验，已有异常记录保留并可在下方检查。执行者需能读取条件字段。</p>}
      </>}
      {rule.kind === 'duplicate' && <>
        <p className="muted">选择1至4个字段。同组值重复的可见记录会列为异常；任一键为NULL时跳过，空字符串参与比较。</p>
        <div className="model-quality-field-options">{fields.filter(field => field.dataType !== 'text').map(field => <label className="model-checkbox" key={field.id}><input type="checkbox" aria-label={`质量规则${index + 1}重复键：${field.name}`} checked={rule.fieldIds?.includes(field.id) ?? false} disabled={!rule.fieldIds?.includes(field.id) && (rule.fieldIds?.length ?? 0) >= 4} onChange={event => update(index, { ...rule, fieldIds: event.target.checked ? [...rule.fieldIds ?? [], field.id] : rule.fieldIds?.filter(id => id !== field.id) })} />{field.name}</label>)}</div>
      </>}
    </fieldset>)}
  </section>
}
