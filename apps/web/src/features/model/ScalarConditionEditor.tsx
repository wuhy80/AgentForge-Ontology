import type { Expression, Property } from '../../lib/types'
import { operators } from '../query/query'

export function initialScalarCondition(properties: Property[]): Expression {
  const field = properties[0]
  return { op: 'eq', field: field?.id ?? '', value: field?.dataType === 'boolean' ? true : '' }
}

export function ScalarConditionEditor({ value, fields, onChange, disabled, depth = 0, label = '分支' }: { value: Expression; fields: Property[]; onChange: (next: Expression) => void; disabled: boolean; depth?: number; label?: string }) {
  const group = ['and', 'or', 'not'].includes(value.op)
  const field = fields.find(item => item.id === value.field)
  const noValue = ['isNull', 'isNotNull'].includes(value.op), isSet = ['in', 'notIn'].includes(value.op)
  const allowed = field?.enumId || field?.dataType === 'boolean' ? ['eq', 'ne', 'in', 'notIn', 'isNull', 'isNotNull'] : ['eq', 'ne', 'gt', 'gte', 'lt', 'lte', 'in', 'notIn', 'isNull', 'isNotNull']
  const text = Array.isArray(value.value) ? value.value.map(String).join('\n') : value.value == null ? '' : String(value.value)
  return <div className="model-route-condition">
    <label className="field">条件类型<select aria-label={`${label}条件类型`} value={group ? value.op : 'condition'} disabled={disabled} onChange={event => onChange(event.target.value === 'condition' ? initialScalarCondition(fields) : { op: event.target.value, args: [initialScalarCondition(fields)] })}>
      <option value="condition">字段比较</option>{depth < 4 && <><option value="and">全部满足</option><option value="or">任一满足</option><option value="not">不满足</option></>}
    </select></label>
    {group ? <>
      {(value.args ?? []).map((child, index) => <div key={index}><ScalarConditionEditor label={label} value={child} fields={fields} disabled={disabled} depth={depth + 1} onChange={next => onChange({ ...value, args: value.args!.map((item, i) => i === index ? next : item) })} />
        {value.args!.length > 1 && <button type="button" className="button subtle" disabled={disabled} onClick={() => onChange({ ...value, args: value.args!.filter((_, i) => i !== index) })}>移除此子条件</button>}</div>)}
      {value.op !== 'not' && <button type="button" className="button subtle" disabled={disabled || depth >= 4 || (value.args?.length ?? 0) >= 8} onClick={() => onChange({ ...value, args: [...value.args ?? [], initialScalarCondition(fields)] })}>添加子条件</button>}
    </> : <div className="model-route-fields">
      <label className="field">字段<select aria-label={`${label}字段`} disabled={disabled} value={value.field} onChange={event => { const property = fields.find(item => item.id === event.target.value); onChange({ op: 'eq', field: event.target.value, value: property?.dataType === 'boolean' ? true : '' }) }}><option value="">选择字段</option>{fields.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}</select></label>
      <label className="field">运算符<select aria-label={`${label}运算符`} disabled={disabled} value={value.op} onChange={event => { const op = event.target.value; onChange({ op, field: value.field, ...(['isNull', 'isNotNull'].includes(op) ? {} : { value: ['in', 'notIn'].includes(op) ? [field?.dataType === 'boolean' ? true : ''] : field?.dataType === 'boolean' ? true : '' }) }) }}>{operators.filter(item => allowed.includes(item.value)).map(item => <option key={item.value} value={item.value}>{item.label}</option>)}</select></label>
      {!noValue && <label className="field">{isSet ? '集合值（每行一个，最多20个）' : '比较值'}{isSet ? <textarea aria-label={`${label}集合值`} rows={3} disabled={disabled} value={text} onChange={event => onChange({ ...value, value: event.target.value.split('\n').map(item => field?.dataType === 'boolean' ? item === 'true' ? true : item === 'false' ? false : item : item) })} />
        : field?.dataType === 'boolean' ? <select aria-label={`${label}比较值`} disabled={disabled} value={text} onChange={event => onChange({ ...value, value: event.target.value === 'true' })}><option value="true">是</option><option value="false">否</option></select>
          : field?.enumId && field.enumValues ? <select aria-label={`${label}比较值`} disabled={disabled} value={text} onChange={event => onChange({ ...value, value: event.target.value })}><option value="">选择枚举值</option>{field.enumValues.map(item => <option key={item.code} value={item.code}>{item.label}（{item.code}）</option>)}</select>
            : <input aria-label={`${label}比较值`} disabled={disabled} value={text} onChange={event => onChange({ ...value, value: event.target.value })} />}</label>}
    </div>}
  </div>
}
