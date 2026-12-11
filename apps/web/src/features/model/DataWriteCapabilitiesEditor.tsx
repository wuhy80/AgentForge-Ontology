import type { Callable, DataWriteCapability, DefinitionRecord } from '../../lib/types'

const operations = [{ id: 'create', label: '创建' }, { id: 'update', label: '更新' }, { id: 'delete', label: '删除' }, { id: 'upsert', label: '创建或更新' }] as const

export function DataWriteCapabilitiesEditor({ callable, schemas, links, disabled, onChange }: {
  callable: Callable; schemas: DefinitionRecord[]; links: DefinitionRecord[]; disabled: boolean; onChange: (value: Callable) => void
}) {
  if (callable.sideEffects !== 'dataWrite') return null
  const items = callable.dataWrite ?? []
  function update(index: number, patch: Partial<DataWriteCapability>) {
    onChange({ ...callable, dataWrite: items.map((item, offset) => offset === index ? { ...item, ...patch } : item) })
  }
  function add(kind: 'schemaId' | 'linkId') {
    onChange({ ...callable, dataWrite: [...items, { [kind]: '', operations: [] }] })
  }
  return <section aria-label="业务写入范围">
    <div className="model-section-heading"><div><h3>业务写入范围</h3><p className="muted">按稳定对象或托管关系 ID 声明允许暂存的操作；运行者仍须拥有每条数据的行列权限。批量方法沿用四种基本操作声明。</p></div>
      <button type="button" className="button" disabled={disabled || items.length >= 32} onClick={() => add('schemaId')}>添加写入对象</button>
      <button type="button" className="button" disabled={disabled || !!callable.recordRead || items.length >= 32} onClick={() => add('linkId')}>添加写入关系</button></div>
    {!items.length && <p className="notice">至少声明一个目标和一种写操作后才能保存。</p>}
    {items.map((item, index) => {
      const relation = item.linkId !== undefined
      const target = relation ? 'linkId' : 'schemaId'
      const label = relation ? '写入关系' : '写入对象'
      const entries = relation ? links.filter(entry => !entry.definition.link?.contextSchemaId) : schemas
      return <fieldset key={index} className="model-fieldset" disabled={disabled}><legend>{label} {index + 1}</legend>
      <label>{relation ? '托管关系' : '对象模型'}<select className="field" aria-label={`${label}${index + 1}`} value={item[target]} onChange={(event) => update(index, { [target]: event.target.value })}>
        <option value="">选择已生效目标</option>
        {item[target] && !entries.some((entry) => entry.definition.id === item[target]) && <option value={item[target]}>当前目标（无目录权限）</option>}
        {entries.map(({ definition }) => <option key={definition.id} value={definition.id} disabled={items.some((other, position) => position !== index && other[target] === definition.id)}>{definition.name}</option>)}
      </select></label>
      <div className="model-inline-actions">{operations.filter(({ id }) => !relation || id === 'create' || id === 'delete').map((operation) => <label key={operation.id} className="model-checkbox"><input type="checkbox" checked={item.operations.includes(operation.id)} onChange={(event) => update(index, { operations: event.target.checked ? [...item.operations, operation.id] : item.operations.filter((name) => name !== operation.id) })} />{operation.label}</label>)}</div>
      <button type="button" className="button subtle" onClick={() => onChange({ ...callable, dataWrite: items.filter((_, position) => position !== index) })}>移除此{relation ? '写入关系' : '写入对象'}</button>
    </fieldset>
    })}
    <p className="muted">源码仅暂存计划，不读取数据、不立即写入、不返回新记录 ID。所有计划待输出校验通过后在一个事务内提交；无权、冲突或类型错误回滚整批。此能力仅供当前用户会话正式调用，MCP 和外部令牌不可调用。</p>
  </section>
}
