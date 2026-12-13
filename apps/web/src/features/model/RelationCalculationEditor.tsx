import { useCallback, useEffect, useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { CalculationRelationStep, Property, SchemaLink } from '../../lib/types'
import { ScalarConditionEditor, initialScalarCondition } from './ScalarConditionEditor'
import { scalarConditionFields } from './scalar-condition'
import { relationCalculationPath, relationCalculationSteps, validateRelationCalculation, type RelationCalculation } from './relation-calculation'

interface StepCatalog { id: string; origin?: string; fields?: Property[]; error?: string }

export function RelationCalculationEditor({ api, schemaId, calculation, locked, allowPath = false, allowInputChange = false, onChange, onValidationChange }: {
  api: ApiClient; schemaId?: string; calculation: RelationCalculation; locked: boolean; allowPath?: boolean; allowInputChange?: boolean; onChange: (value: RelationCalculation) => void; onValidationChange?: (error: string | undefined) => void
}) {
  const expression = calculation.expression
  const relation = expression.relation!
  const steps = relationCalculationSteps(relation)
  const unsupportedPath = !!relation.path && !allowPath
  const pathLocked = locked || unsupportedPath
  const inputLocked = unsupportedPath || locked && !allowInputChange
  const [catalogs, setCatalogs] = useState<Record<number, StepCatalog>>({})
  const reportCatalog = useCallback((index: number, catalog: StepCatalog) => setCatalogs(previous => ({ ...previous, [index]: catalog })), [])
  const currentCatalog = (index: number) => {
    const catalog = catalogs[index]
    return catalog?.id === steps[index].neighborSchemaId && catalog.origin === (index === 0 ? schemaId : steps[index - 1].neighborSchemaId) ? catalog : undefined
  }
  const pathFields = steps.map((_, index) => currentCatalog(index)?.fields)
  const fields = pathFields.at(-1)
  const numericFields = fields?.filter(field => !field.deprecated && !field.calculation && ['decimal', 'int64'].includes(field.dataType)) ?? []
  const validation = validateRelationCalculation(calculation, fields, pathFields)
  const catalogError = steps.map((_, index) => currentCatalog(index)?.error).find(Boolean)
  const loading = steps.findIndex((step, index) => step.neighborSchemaId && !currentCatalog(index)?.fields)
  const error = catalogError || validation
  const pending = !error && loading >= 0 ? `正在读取第${loading + 1}层对端属性…` : undefined
  useEffect(() => { onValidationChange?.(inputLocked ? undefined : error || pending) }, [error, pending, inputLocked, onValidationChange])

  function updateSteps(next: CalculationRelationStep[], keepField = true) {
    setCatalogs(previous => Object.fromEntries(Object.entries(previous).filter(([position, catalog]) => {
      const index = Number(position)
      return next[index]?.neighborSchemaId === catalog.id && catalog.origin === (index === 0 ? schemaId : next[index - 1]?.neighborSchemaId)
    })))
    onChange({ ...calculation, expression: { ...expression, relation: relationCalculationPath(next, keepField ? relation.fieldId : undefined) } })
  }

  return <>
    <label>汇总运算<select className="field" disabled={pathLocked} value={expression.op} onChange={event => {
      const op = event.target.value as typeof expression.op
      onChange({ ...calculation, expression: { ...expression, op, relation: { ...relation, fieldId: op === 'count' ? undefined : relation.fieldId } } })
    }}>
      <option value="count">计数</option><option value="sum">求和</option><option value="avg">平均值</option><option value="min">最小值</option><option value="max">最大值</option>
    </select></label>
    {expression.op !== 'count' && <label>对端数值属性<select className="field" disabled={inputLocked} value={relation.fieldId ?? ''} onChange={event =>
      onChange({ ...calculation, expression: { ...expression, relation: { ...relation, fieldId: event.target.value || undefined } } })}>
      <option value="">选择最终对端的数值属性</option>
      {relation.fieldId && !numericFields.some(field => field.id === relation.fieldId) && <option value={relation.fieldId}>{relation.fieldId}</option>}
      {numericFields.map(field => <option key={field.id} value={field.id}>{field.name}</option>)}
    </select></label>}
    <div className="model-relation-path">
      {steps.map((step, index) => <RelationStepEditor key={index} api={api} originId={index === 0 ? schemaId : steps[index - 1].neighborSchemaId}
        step={step} index={index} multiple={steps.length > 1} locked={pathLocked} inputLocked={inputLocked} reportCatalog={reportCatalog}
        onChange={(value, endpointChanged) => updateSteps(endpointChanged ? [...steps.slice(0, index), value] : steps.map((item, position) => position === index ? value : item), !endpointChanged)}
        onRemove={index > 0 && !pathLocked ? () => updateSteps(steps.slice(0, index), false) : undefined} />)}
      {!pathLocked && allowPath && <button type="button" className="button subtle" disabled={steps.length >= 4 || !steps.at(-1)?.neighborSchemaId || !fields || !!catalogError}
        onClick={() => updateSteps([...steps, { linkId: '', direction: 'out', neighborSchemaId: '' }], false)}>添加下一层关系</button>}
    </div>
    {unsupportedPath && <p className="notice model-relation-condition">当前服务未声明多跳汇总能力，此路径仅供查看。</p>}
    <p className="muted model-relation-condition">仅汇总当前账号可见且符合每层条件的记录。{allowPath || relation.path ? '最多连接4条关系，同一根对象到达同一终点只汇总一次；所有汇总共用4096次关联展开预算。' : '当前服务支持单层关系汇总。'}计数在没有记录时为0；其他运算忽略空值，没有有效数值时为空。平均值按本属性的小数位数四舍五入。</p>
    {error && <p role="alert" className="notice notice-error model-relation-condition">{error}</p>}
    {pending && <p role="status" className="muted model-relation-condition">{pending}</p>}
  </>
}

function RelationStepEditor({ api, originId, step, index, multiple, locked, inputLocked, onChange, onRemove, reportCatalog }: {
  api: ApiClient; originId?: string; step: CalculationRelationStep; index: number; multiple: boolean; locked: boolean; inputLocked: boolean
  onChange: (step: CalculationRelationStep, endpointChanged: boolean) => void; onRemove?: () => void; reportCatalog: (index: number, value: StepCatalog) => void
}) {
  const [links, setLinks] = useState<SchemaLink[]>([])
  const [catalog, setCatalog] = useState<{ id: string; fields: Property[] }>()
  const [linkError, setLinkError] = useState('')
  const [fieldError, setFieldError] = useState('')
  useEffect(() => {
    setLinks([]); setLinkError('')
    if (!originId) return
    const controller = new AbortController()
    api.schemaLinks(originId, controller.signal).then(items => {
      if (!controller.signal.aborted) setLinks(items.filter(item => item.hasStorageBinding && item.storageMode === 'managed' && !item.contextSchemaId))
    }).catch(cause => { if (!controller.signal.aborted) setLinkError(String(cause.message || cause)) })
    return () => controller.abort()
  }, [api, originId])
  useEffect(() => {
    setCatalog(undefined); setFieldError('')
    if (!step.neighborSchemaId) return
    const controller = new AbortController()
    api.getCurrent(step.neighborSchemaId, controller.signal).then(item => {
      if (controller.signal.aborted) return
      if (!item.definition.schema || item.definition.schema.storageBinding) {
        setFieldError('跨关系汇总仅支持平台托管的对端对象。')
        return
      }
      setCatalog({ id: step.neighborSchemaId, fields: item.definition.schema.properties })
    }).catch(cause => { if (!controller.signal.aborted) setFieldError(String(cause.message || cause)) })
    return () => controller.abort()
  }, [api, step.neighborSchemaId])
  const fields = catalog?.id === step.neighborSchemaId ? catalog.fields : undefined
  useEffect(() => { reportCatalog(index, { id: step.neighborSchemaId, origin: originId, fields, error: linkError || fieldError }) }, [index, step.neighborSchemaId, originId, fields, linkError, fieldError, reportCatalog])
  const conditionFields = scalarConditionFields(fields ?? [], true)
  const selected = step.linkId ? step.linkId + ':' + step.direction : ''
  const prefix = multiple ? `第${index + 1}层` : ''
  return <section className="model-relation-step">
    {multiple && <div className="model-relation-step-heading"><h4>第{index + 1}层关系</h4>{onRemove && <button type="button" className="button subtle" onClick={onRemove}>移除此层及后续</button>}</div>}
    <label>{multiple ? '关系' : '汇总关系'}<select aria-label={multiple ? `${prefix}关系` : undefined} className="field" disabled={locked || !originId} value={selected} onChange={event => {
      const item = links.find(link => link.linkRef.id + ':' + link.direction === event.target.value)
      onChange({ linkId: item?.linkRef.id ?? '', direction: item?.direction ?? 'out', neighborSchemaId: item?.targetSchemaId ?? '' }, true)
    }}>
      <option value="">选择托管关系</option>
      {selected && !links.some(item => item.linkRef.id + ':' + item.direction === selected) && <option value={selected}>{step.linkId}</option>}
      {links.map(item => <option key={item.linkRef.id + ':' + item.direction} value={item.linkRef.id + ':' + item.direction}>{item.name}（{item.direction === 'out' ? '正向' : '反向'}）</option>)}
    </select></label>
    <div className="model-relation-condition">
      <label className="model-checkbox"><input type="checkbox" checked={!!step.where} disabled={inputLocked || !conditionFields.length} onChange={event =>
        onChange({ ...step, where: event.target.checked ? initialScalarCondition(conditionFields) : undefined }, false)} />{prefix}筛选对端记录</label>
      {step.where && <fieldset className="model-route-branch"><legend>{prefix}汇总条件</legend>
        <ScalarConditionEditor label={`${prefix}汇总`} value={step.where} fields={conditionFields} disabled={inputLocked} onChange={where => onChange({ ...step, where }, false)} />
      </fieldset>}
    </div>
  </section>
}
