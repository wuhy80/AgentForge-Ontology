import { Plus, Trash2 } from 'lucide-react'
import type { DefinitionRecord, Property, Schema, SchemaLifecycle } from '../../lib/types'
import { MAX_LIFECYCLE_NAME, MAX_LIFECYCLE_STAGES, MAX_LIFECYCLE_TRANSITIONS } from './model-helpers'
import { LifecycleRoutingEditor } from './LifecycleRoutingEditor'

const newID = () => crypto.randomUUID()

function matchesParameter(field: Property, parameter: Property) {
  return field.id && !['file', 'image'].includes(field.dataType) && field.dataType !== 'longtext' && !field.calculation && !field.enumId && !parameter.enumId &&
    field.dataType === parameter.dataType && (field.precision ?? 0) === (parameter.precision ?? 0) &&
    (field.scale ?? 0) === (parameter.scale ?? 0) && (!field.nullable || parameter.nullable)
}

/**
 * Declares the record lifecycle that travels with the Schema definition. Stages
 * and transitions keep stable IDs, so renaming the display text never changes a
 * record's current stage or its history. Declared routing stages are traversed
 * atomically when entered; publication itself never moves existing records.
 */
export function SchemaLifecycleEditor({ schema, disabled, onChange, functions = [] }: {
  schema: Schema
  disabled: boolean
  onChange: (schema: Schema) => void
  functions?: DefinitionRecord[]
}) {
  const lifecycle = schema.lifecycle
  const computeFunctions = functions.filter(({ definition }) => {
    const fn = definition.function
    return fn?.runtime && fn.sideEffects === 'none' && (fn.input?.length ?? 0) <= 8 && !fn.recordRead &&
      !fn.dataWrite?.length && !fn.artifactRef && !fn.functionId
  })
  if (schema.storageBinding) return <p className="model-inline-empty">外部映射模型的阶段由来源系统维护，暂不支持在此声明记录流程。</p>
  if (!lifecycle) return <>
    <div className="model-section-heading">
      <div><h3>记录流程</h3><p className="muted">为对象声明业务阶段与流转，托管记录的详情按当前定义显示阶段和历史。</p></div>
      <button type="button" className="button subtle" disabled={disabled}
        onClick={() => { const id = newID(); onChange({ ...schema, lifecycle: { initialStageId: id, stages: [{ id, name: '草稿' }], transitions: [] } }) }}>
        <Plus size={15} />添加记录流程
      </button>
    </div>
    <div className="model-inline-empty">尚未声明记录流程。未声明时记录详情不显示阶段与流转入口。</div>
  </>
  const stages = lifecycle.stages ?? []
  const transitions = lifecycle.transitions ?? []
  const referenced = new Set(transitions.flatMap((transition) => [transition.from, transition.to]))
  const apply = (next: SchemaLifecycle) => onChange({ ...schema, lifecycle: next })
  const updateStage = (index: number, patch: Partial<SchemaLifecycle['stages'][number]>) =>
    apply({ ...lifecycle, stages: stages.map((stage, position) => position === index ? { ...stage, ...patch } : stage) })
  const updateTransition = (index: number, patch: Partial<NonNullable<SchemaLifecycle['transitions']>[number]>) =>
    apply({ ...lifecycle, transitions: transitions.map((transition, position) => position === index ? { ...transition, ...patch } : transition) })
  const addStage = () => {
    if (stages.length >= MAX_LIFECYCLE_STAGES) return
    apply({ ...lifecycle, stages: [...stages, { id: newID(), name: `阶段${stages.length + 1}` }] })
  }
  const removeStage = (index: number) => {
    const stage = stages[index]
    if (stages.length <= 1 || stage.id === lifecycle.initialStageId || referenced.has(stage.id)) return
    apply({ ...lifecycle, stages: stages.filter((_, position) => position !== index) })
  }
  const addTransition = () => {
    if (transitions.length >= MAX_LIFECYCLE_TRANSITIONS || stages.length < 2) return
    const from = stages[0], to = stages.find((stage) => stage.id !== from.id)!
    apply({ ...lifecycle, transitions: [...transitions, { id: newID(), name: `${from.name} → ${to.name}`, from: from.id, to: to.id }] })
  }
  const removeTransition = (index: number) =>
    apply({ ...lifecycle, transitions: transitions.filter((_, position) => position !== index) })

  return <>
    <div className="model-section-heading">
      <div><h3>记录流程</h3><p className="muted">阶段与流转随当前定义发布，不需要数据库迁移。已有记录停留在原阶段；移除某阶段后该记录显示阶段未知并暂停流转。</p></div>
      <div className="model-inline-actions">
        <button type="button" className="button subtle" disabled={disabled} onClick={() => onChange({ ...schema, lifecycle: undefined })}>移除记录流程</button>
      </div>
    </div>
    <p className="model-lifecycle-note">当前 {stages.length} / {MAX_LIFECYCLE_STAGES} 个阶段，{transitions.length} / {MAX_LIFECYCLE_TRANSITIONS} 条流转。阶段和流转名称最多 {MAX_LIFECYCLE_NAME} 个字符且不能重复。</p>
    {stages.map((stage, index) => <div key={stage.id}><div className="model-lifecycle-row">
      <label>阶段名称<input className="field" value={stage.name} maxLength={MAX_LIFECYCLE_NAME} disabled={disabled}
        aria-label={`阶段${index + 1}名称`} onChange={(event) => updateStage(index, { name: event.target.value })} /></label>
      <label className="model-lifecycle-initial"><input type="radio" name={`lifecycle-initial-${schema.mode}`} disabled={disabled}
        aria-label={`设为初始阶段${index + 1}`} checked={stage.id === lifecycle.initialStageId}
        onChange={() => apply({ ...lifecycle, initialStageId: stage.id, stages: stages.map((item) =>
          item.computeOnCreate ? { ...item, computeOnCreate: undefined } : item) })} />初始阶段</label>
      <button type="button" className="button subtle model-icon-button" aria-label={`删除阶段${index + 1}`}
        disabled={disabled || stages.length <= 1 || stage.id === lifecycle.initialStageId || referenced.has(stage.id)}
        title={referenced.has(stage.id) ? '该阶段仍有流转引用，请先删除相关流转' : stage.id === lifecycle.initialStageId ? '初始阶段不能删除，请先切换初始阶段' : undefined}
        onClick={() => removeStage(index)}><Trash2 size={16} /></button>
    </div>
      <label className="field">进入阶段后计算
        <select aria-label={`阶段${index + 1}计算函数`} value={stage.computeFunctionId ?? ''} disabled={disabled || !!stage.routing}
          onChange={(event) => updateStage(index, { computeFunctionId: event.target.value || undefined, computeInputs: undefined,
            ...(!event.target.value ? { computeOnCreate: undefined, computeOnUpdate: undefined, computeOnLinkCreate: undefined, computeOnLinkDelete: undefined } : {}) })}>
          <option value="">不执行计算</option>
          {stage.computeFunctionId && !computeFunctions.some(({ definition }) => definition.id === stage.computeFunctionId) &&
            <option value={stage.computeFunctionId}>当前函数不可选</option>}
          {computeFunctions.map(({ definition }) => <option key={definition.id} value={definition.id}>{definition.name}</option>)}
        </select>
      </label>
      {stage.computeFunctionId && <div className="model-inline-actions">
        {stage.id === lifecycle.initialStageId && <label className="model-lifecycle-initial"><input type="checkbox"
          checked={!!stage.computeOnCreate} disabled={disabled} onChange={(event) => updateStage(index, { computeOnCreate: event.target.checked || undefined })} />创建记录时也计算</label>}
        <label className="model-lifecycle-initial"><input type="checkbox" checked={!!stage.computeOnUpdate} disabled={disabled}
          onChange={(event) => updateStage(index, { computeOnUpdate: event.target.checked || undefined })} />在此阶段更新记录时也计算</label>
        <label className="model-lifecycle-initial"><input type="checkbox" checked={!!stage.computeOnLinkCreate} disabled={disabled}
          onChange={(event) => updateStage(index, { computeOnLinkCreate: event.target.checked || undefined })} />建立与此记录的关系时计算</label>
        <label className="model-lifecycle-initial"><input type="checkbox" checked={!!stage.computeOnLinkDelete} disabled={disabled}
          onChange={(event) => updateStage(index, { computeOnLinkDelete: event.target.checked || undefined })} />移除与此记录的关系时计算</label>
      </div>}
      {computeFunctions.find(({ definition }) => definition.id === stage.computeFunctionId)?.definition.function?.input?.map((parameter) => {
        const fields = schema.properties.filter((field) => matchesParameter(field, parameter))
        const bound = stage.computeInputs?.[parameter.id] ?? ''
        return <label className="field" key={parameter.id}>参数「{parameter.name}」读取字段
          <select disabled={disabled} value={bound} onChange={(event) => {
            const computeInputs = { ...stage.computeInputs }
            if (event.target.value) computeInputs[parameter.id] = event.target.value
            else delete computeInputs[parameter.id]
            updateStage(index, { computeInputs })
          }}>
            <option value="">请选择字段</option>
            {bound && !fields.some((field) => field.id === bound) && <option value={bound}>已绑定字段不可用</option>}
            {fields.map((field) => <option key={field.id} value={field.id}>{field.name}</option>)}
          </select>
        </label>
      })}
      <details>
        <summary>阶段{index + 1}审批</summary>
        {stage.approval ? <>
          <label className="field">办理人来源
            <select aria-label={`阶段${index + 1}办理人来源`} value={stage.approval.assigneeRoleId !== undefined ? 'assigneeRoleId' : stage.approval.assigneeUserGroupId !== undefined ? 'assigneeUserGroupId' : 'assignee'} disabled={disabled}
              onChange={event => updateStage(index, { approval: { ...stage.approval!, assignee: undefined, assigneeRoleId: undefined, assigneeUserGroupId: undefined, [event.target.value]: '' } })}>
              <option value="assignee">指定账号</option><option value="assigneeRoleId">角色成员</option><option value="assigneeUserGroupId">用户组成员</option>
            </select>
          </label>
          <label className="field">办理人标识
            <input className="field" aria-label={`阶段${index + 1}办理人标识`} value={stage.approval.assigneeRoleId ?? stage.approval.assigneeUserGroupId ?? stage.approval.assignee ?? ''} maxLength={36} placeholder="账号、角色或用户组 UUID"
              disabled={disabled} onChange={(event) => updateStage(index, { approval: { ...stage.approval!, [stage.approval!.assigneeRoleId !== undefined ? 'assigneeRoleId' : stage.approval!.assigneeUserGroupId !== undefined ? 'assigneeUserGroupId' : 'assignee']: event.target.value.trim() } })} />
          </label>
          <label className="field">通过方式
            <select aria-label={`阶段${index + 1}通过方式`} value={stage.approval.mode ?? 'any'} disabled={disabled} onChange={event => updateStage(index, { approval: { ...stage.approval!, mode: event.target.value as 'any' | 'all' } })}>
              <option value="any">或签（一人通过）</option><option value="all">会签（全部通过）</option>
            </select>
          </label>
          <p className="muted">进入阶段时确定办理人，排除提交人；候选池最多20人且须有记录读写权限。任一退回会结束本轮审批。</p>
          <label className="model-lifecycle-initial">
            <input type="checkbox" aria-label={`阶段${index+1}自动催办`} checked={(stage.approval.reminderLimit??0)>0} disabled={disabled} onChange={event=>updateStage(index,{approval:{...stage.approval!,reminderAfterMinutes:event.target.checked?60:undefined,reminderEveryMinutes:event.target.checked?60:undefined,reminderLimit:event.target.checked?3:undefined}})} />
            自动催办
          </label>
          {(stage.approval.reminderLimit??0)>0 && <>
            <p className="muted">进入阶段时固定每个待办的提醒计划。修改只影响新待办；提交人可在审批记录中停止已有提醒。</p>
            <label className="field">首次等待（分钟）<input type="number" min={5} max={10080} aria-label={`阶段${index+1}首次催办等待`} value={stage.approval.reminderAfterMinutes??60} disabled={disabled} onChange={event=>updateStage(index,{approval:{...stage.approval!,reminderAfterMinutes:Number(event.target.value)}})} /></label>
            <label className="field">重复间隔（分钟）<input type="number" min={5} max={10080} aria-label={`阶段${index+1}催办间隔`} value={stage.approval.reminderEveryMinutes??60} disabled={disabled} onChange={event=>updateStage(index,{approval:{...stage.approval!,reminderEveryMinutes:Number(event.target.value)}})} /></label>
            <label className="field">最多提醒次数<input type="number" min={1} max={20} aria-label={`阶段${index+1}最多催办次数`} value={stage.approval.reminderLimit??3} disabled={disabled} onChange={event=>updateStage(index,{approval:{...stage.approval!,reminderLimit:Number(event.target.value)}})} /></label>
          </>}
          {(['approveTransitionId', 'returnTransitionId'] as const).map((key) => <label className="field" key={key}>
            {key === 'approveTransitionId' ? '通过流转' : '退回流转'}
            <select value={stage.approval![key]} disabled={disabled}
              onChange={(event) => updateStage(index, { approval: { ...stage.approval!, [key]: event.target.value } })}>
              <option value="">请选择流转</option>
              {transitions.filter(({ from }) => from === stage.id).map(({ id, name }) => <option key={id} value={id}>{name}</option>)}
            </select>
          </label>)}
          <button type="button" className="button subtle" disabled={disabled} onClick={() => updateStage(index, { approval: undefined })}>关闭阶段审批</button>
        </> : <button type="button" className="button subtle" disabled={disabled || !!stage.routing || stage.id === lifecycle.initialStageId}
          onClick={() => updateStage(index, { approval: { assignee: '', approveTransitionId: '', returnTransitionId: '' } })}>配置阶段审批</button>}
      </details>
      <details>
        <summary>阶段{index + 1}条件分支</summary>
        {stage.routing ? <>
          <LifecycleRoutingEditor schema={schema} stageId={stage.id} value={stage.routing} disabled={disabled} onChange={routing => updateStage(index, { routing })} />
          <button type="button" className="button subtle" disabled={disabled} onClick={() => updateStage(index, { routing: undefined })}>关闭条件分支</button>
        </> : <><p className="muted">进入该阶段后按字段值自动选择流转，可连接下一层判断或审批阶段。不能与审批、计算或通知账号同时配置。</p><button type="button" className="button subtle" disabled={disabled || stage.id === lifecycle.initialStageId || !!stage.approval || !!stage.computeFunctionId || !!stage.notifyAccountIds?.length} onClick={() => {
          const field = schema.properties.find(item => !item.calculation && !item.fileKind && !['longtext', 'file', 'image'].includes(item.dataType))
          updateStage(index, { routing: { branches: [{ when: { op: 'eq', field: field?.id ?? '', value: field?.dataType === 'boolean' ? true : '' }, transitionId: '' }], defaultTransitionId: '' } })
        }}>配置条件分支</button></>}
      </details>
      <details>
        <summary>阶段{index + 1}通知账号</summary>
        {(stage.notifyAccountIds ?? []).map((id, position) => <div className="model-inline-actions" key={position}>
          <input className="field" aria-label={`阶段${index + 1}通知账号${position + 1}`} value={id} maxLength={36} disabled={disabled}
            placeholder="账号 UUID"
            onChange={(event) => updateStage(index, { notifyAccountIds: stage.notifyAccountIds!.map((value, offset) => offset === position ? event.target.value.trim() : value) })} />
          <button type="button" className="button subtle" disabled={disabled}
            onClick={() => updateStage(index, { notifyAccountIds: stage.notifyAccountIds!.filter((_, offset) => offset !== position) })}>移除账号</button>
        </div>)}
        <button type="button" className="button subtle" disabled={disabled || !!stage.routing || (stage.notifyAccountIds?.length ?? 0) >= 20}
          onClick={() => updateStage(index, { notifyAccountIds: [...(stage.notifyAccountIds ?? []), ''] })}>添加通知账号</button>
      </details>
    </div>)}
    <div className="model-section-heading model-lifecycle-heading">
      <div><h4>阶段流转</h4></div>
      <div className="model-inline-actions">
        <button type="button" className="button subtle" disabled={disabled || stages.length >= MAX_LIFECYCLE_STAGES} onClick={addStage}><Plus size={15} />添加阶段</button>
        <button type="button" className="button subtle" disabled={disabled || stages.length < 2 || transitions.length >= MAX_LIFECYCLE_TRANSITIONS} onClick={addTransition}><Plus size={15} />添加流转</button>
      </div>
    </div>
    {transitions.length === 0 && <div className="model-inline-empty">尚未声明流转。记录只有初始阶段，无法推进。</div>}
    {transitions.map((transition, index) => <div className="model-lifecycle-row model-lifecycle-transition" key={transition.id}>
      <label>流转名称<input className="field" value={transition.name} maxLength={MAX_LIFECYCLE_NAME} disabled={disabled}
        aria-label={`流转${index + 1}名称`} onChange={(event) => updateTransition(index, { name: event.target.value })} /></label>
      <label>起点<select className="field" disabled={disabled} aria-label={`流转${index + 1}起点`} value={transition.from}
        onChange={(event) => updateTransition(index, { from: event.target.value })}>{stages.map((stage) => <option key={stage.id} value={stage.id}>{stage.name}</option>)}</select></label>
      <label>终点<select className="field" disabled={disabled} aria-label={`流转${index + 1}终点`} value={transition.to}
        onChange={(event) => updateTransition(index, { to: event.target.value })}>{stages.map((stage) => <option key={stage.id} value={stage.id}>{stage.name}</option>)}</select></label>
      <button type="button" className="button subtle model-icon-button" aria-label={`删除流转${index + 1}`} disabled={disabled}
        onClick={() => removeTransition(index)}><Trash2 size={16} /></button>
    </div>)}
  </>
}
