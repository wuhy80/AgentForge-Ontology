import { useEffect, useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { Property, SchemaLink } from '../../lib/types'

type Calculation = NonNullable<Property['calculation']>

export function RelationCalculationEditor({ api, schemaId, calculation, locked, onChange }: {
  api: ApiClient; schemaId?: string; calculation: Calculation; locked: boolean; onChange: (value: Calculation) => void
}) {
  const expression = calculation.expression
  const relation = expression.relation!
  const [links, setLinks] = useState<SchemaLink[]>([])
  const [fields, setFields] = useState<Property[]>([])
  const [linkError, setLinkError] = useState('')
  const [fieldError, setFieldError] = useState('')
  useEffect(() => {
    if (!schemaId) return
    const controller = new AbortController()
    setLinkError('')
    api.schemaLinks(schemaId, controller.signal).then(items => {
      if (!controller.signal.aborted) setLinks(items.filter(item => item.hasStorageBinding && item.storageMode === 'managed'))
    }).catch(cause => { if (!controller.signal.aborted) setLinkError(String(cause.message || cause)) })
    return () => controller.abort()
  }, [api, schemaId])
  useEffect(() => {
    setFields([])
    setFieldError('')
    if (!relation.neighborSchemaId || expression.op !== 'sum') return
    const controller = new AbortController()
    api.getCurrent(relation.neighborSchemaId, controller.signal).then(item => {
      if (!controller.signal.aborted) setFields((item.definition.schema?.properties ?? []).filter(f =>
        !f.deprecated && !f.calculation && (f.dataType === 'decimal' || f.dataType === 'int64')))
    }).catch(cause => { if (!controller.signal.aborted) setFieldError(String(cause.message || cause)) })
    return () => controller.abort()
  }, [api, relation.neighborSchemaId, expression.op])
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
    <label>汇总运算<select className="field" disabled={locked} value={expression.op} onChange={event =>
      onChange({ ...calculation, expression: { ...expression, op: event.target.value as 'count' | 'sum', relation: { ...relation, fieldId: undefined } } })}>
      <option value="count">计数</option><option value="sum">求和</option>
    </select></label>
    {expression.op === 'sum' && <label>对端数值属性<select className="field" value={relation.fieldId ?? ''} onChange={event =>
      onChange({ ...calculation, expression: { ...expression, relation: { ...relation, fieldId: event.target.value || undefined } } })}>
      <option value="">选择数值属性</option>
      {relation.fieldId && !fields.some(f => f.id === relation.fieldId) && <option value={relation.fieldId}>{relation.fieldId}</option>}
      {fields.map(f => <option key={f.id} value={f.id}>{f.name}</option>)}
    </select></label>}
    {(linkError || fieldError) && <p role="alert" className="notice notice-error">{linkError || fieldError}</p>}
  </>
}
