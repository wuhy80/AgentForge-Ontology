import type { LifecycleRouting, Schema } from '../../lib/types'
import { ScalarConditionEditor, initialScalarCondition } from './ScalarConditionEditor'

export function LifecycleRoutingEditor({ schema, stageId, value, onChange, disabled }: { schema: Schema; stageId: string; value: LifecycleRouting; onChange: (next: LifecycleRouting) => void; disabled: boolean }) {
  const fields = schema.properties.filter(item => item.id && !item.calculation && !item.fileKind && !['longtext', 'file', 'image'].includes(item.dataType))
  const moves = schema.lifecycle?.transitions?.filter(move => move.from === stageId) ?? []
  return <div className="model-routing-editor">
    <p className="muted">按从上到下的顺序匹配，采用第一个满足的条件。都不满足时走默认流转。执行人须能读取全部条件字段。</p>
    <p className="muted">分支首次发布后固定条件、顺序和流转端点；调整流程请新增判断阶段。</p>
    {value.branches.map((branch, index) => <fieldset className="model-route-branch" key={index}><legend>条件分支 {index + 1}</legend>
      <ScalarConditionEditor value={branch.when} fields={fields} disabled={disabled} onChange={when => onChange({ ...value, branches: value.branches.map((item, i) => i === index ? { ...item, when } : item) })} />
      <label className="field">满足时流转<select aria-label={`分支${index + 1}流转`} value={branch.transitionId} disabled={disabled} onChange={event => onChange({ ...value, branches: value.branches.map((item, i) => i === index ? { ...item, transitionId: event.target.value } : item) })}><option value="">选择流转</option>{moves.map(move => <option key={move.id} value={move.id}>{move.name}</option>)}</select></label>
      <div className="model-inline-actions"><button type="button" className="button subtle" disabled={disabled || index === 0} onClick={() => { const branches = [...value.branches]; [branches[index - 1], branches[index]] = [branches[index], branches[index - 1]]; onChange({ ...value, branches }) }}>上移分支</button><button type="button" className="button subtle" disabled={disabled || value.branches.length <= 1} onClick={() => onChange({ ...value, branches: value.branches.filter((_, i) => i !== index) })}>删除分支</button></div>
    </fieldset>)}
    <button type="button" className="button subtle" disabled={disabled || value.branches.length >= 8} onClick={() => onChange({ ...value, branches: [...value.branches, { when: initialScalarCondition(fields), transitionId: '' }] })}>添加条件分支</button>
    <label className="field">默认流转<select aria-label="默认分支流转" value={value.defaultTransitionId} disabled={disabled} onChange={event => onChange({ ...value, defaultTransitionId: event.target.value })}><option value="">选择默认流转</option>{moves.map(move => <option key={move.id} value={move.id}>{move.name}</option>)}</select></label>
  </div>
}
