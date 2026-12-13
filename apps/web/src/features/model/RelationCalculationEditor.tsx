import { useEffect, useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { Property, SchemaLink } from '../../lib/types'
import { ScalarConditionEditor, initialScalarCondition } from './ScalarConditionEditor'
import { scalarConditionFields } from './scalar-condition'
import { validateRelationCalculation, type RelationCalculation } from './relation-calculation'

export function RelationCalculationEditor({ api, schemaId, calculation, locked, allowInputChange = false, onChange, onValidationChange }: {
  api: ApiClient; schemaId?: string; calculation: RelationCalculation; locked: boolean; allowInputChange?: boolean; onChange: (value: RelationCalculation) => void; onValidationChange?: (error: string | undefined) => void
}) {
  const expression = calculation.expression
  const relation = expression.relation!
  const inputLocked = locked && !allowInputChange
  const [links, setLinks] = useState<SchemaLink[]>([])
  const [catalog, setCatalog] = useState<{ id: string; fields: Property[] }>()
  const [linkError, setLinkError] = useState('')
  const [fieldError, setFieldError] = useState('')
  useEffect(() => {
    if (!schemaId) return
    const controller = new AbortController()
    setLinkError('')
    api.schemaLinks(schemaId, controller.signal).then(items => {
      if (!controller.signal.aborted) setLinks(items.filter(item => item.hasStorageBinding && item.storageMode === 'managed' && !item.contextSchemaId))
    }).catch(cause => { if (!controller.signal.aborted) setLinkError(String(cause.message || cause)) })
    return () => controller.abort()
  }, [api, schemaId])
  useEffect(() => {
    setCatalog(undefined)
    setFieldError('')
    if (!relation.neighborSchemaId) return
    const controller = new AbortController()
    api.getCurrent(relation.neighborSchemaId, controller.signal).then(item => {
      if (controller.signal.aborted) return
      if (!item.definition.schema || item.definition.schema.storageBinding) {
        setFieldError('跨关系汇总仅支持平台托管的对端对象。')
        return
      }
      setCatalog({ id: relation.neighborSchemaId, fields: item.definition.schema.properties })
    }).catch(cause => { if (!controller.signal.aborted) setFieldError(String(cause.message || cause)) })
    return () => controller.abort()
  }, [api, relation.neighborSchemaId])
  const fields = catalog?.id === relation.neighborSchemaId ? catalog.fields : undefined
  const numericFields = fields?.filter(f => !f.deprecated && !f.calculation && ['decimal', 'int64'].includes(f.dataType)) ?? []
  const conditionFields = scalarConditionFields(fields ?? [], true)
  const validation = validateRelationCalculation(calculation, fields)
  const error = linkError || fieldError || validation || (relation.neighborSchemaId && !fields ? '正在读取对端属性…' : undefined)
  useEffect(() => { onValidationChange?.(inputLocked ? undefined : error) }, [error, inputLocked, onValidationChange])
  const selected = relation.linkId ? relation.linkId + ':' + relation.direction : ''
  return <>
    <label>汇总关系<select className="field" disabled={locked} value={selected} onChange={event => {
      const item = links.find(link => link.linkRef.id + ':' + link.direction === event.target.value)
      onChange({ ...calculation, expression: { ...expression, relation: { linkId: item?.linkRef.id ?? '', direction: item?.direction ?? 'out', neighborSchemaId: item?.targetSchemaId ?? '' } } })
    }}>
      <option value="">选择托管关系</option>
      {selected && !links.some(item => item.linkRef.id + ':' + item.direction === selected) && <option value={selected}>{relation.linkId}</option>}
      {links.map(item => <option key={item.linkRef.id + ':' + item.direction} value={item.linkRef.id + ':' + item.direction}>{item.name}（{item.direction === 'out' ? '正向' : '反向'}）</option>)}
    </select></label>
    <label>汇总运算<select className="field" disabled={locked} value={expression.op} onChange={event => {
      const op = event.target.value as typeof expression.op
      onChange({ ...calculation, expression: { ...expression, op, relation: { ...relation, fieldId: op === 'count' ? undefined : relation.fieldId } } })
    }}>
      <option value="count">计数</option><option value="sum">求和</option><option value="avg">平均值</option><option value="min">最小值</option><option value="max">最大值</option>
    </select></label>
    {expression.op !== 'count' && <label>对端数值属性<select className="field" disabled={inputLocked} value={relation.fieldId ?? ''} onChange={event =>
      onChange({ ...calculation, expression: { ...expression, relation: { ...relation, fieldId: event.target.value || undefined } } })}>
      <option value="">选择数值属性</option>
      {relation.fieldId && !numericFields.some(f => f.id === relation.fieldId) && <option value={relation.fieldId}>{relation.fieldId}</option>}
      {numericFields.map(f => <option key={f.id} value={f.id}>{f.name}</option>)}
    </select></label>}
    <div className="model-relation-condition">
      <label className="model-checkbox"><input type="checkbox" checked={!!relation.where} disabled={inputLocked || !conditionFields.length} onChange={event =>
        onChange({ ...calculation, expression: { ...expression, relation: { ...relation, where: event.target.checked ? initialScalarCondition(conditionFields) : undefined } } })} />筛选对端记录</label>
      {relation.where && <fieldset className="model-route-branch"><legend>汇总条件</legend>
        <ScalarConditionEditor label="汇总" value={relation.where} fields={conditionFields} disabled={inputLocked} onChange={where => onChange({ ...calculation, expression: { ...expression, relation: { ...relation, where } } })} />
      </fieldset>}
      <p className="muted">仅汇总当前账号可见且符合条件的对端记录。计数在没有记录时为 0；其他运算忽略空值，没有有效数值时为空。平均值按本属性的小数位数四舍五入。</p>
    </div>
    {error && <p role="alert" className="notice notice-error model-relation-condition">{error}</p>}
  </>
}
