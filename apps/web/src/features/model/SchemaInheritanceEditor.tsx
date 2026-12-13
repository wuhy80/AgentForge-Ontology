import type { DefinitionRecord, Schema } from '../../lib/types'

export function inheritSchema(schema: Schema, base?: DefinitionRecord): Schema {
  const properties = schema.properties.filter(field => !field.inheritedFrom)
  const indexes = (schema.indexes ?? []).filter(index => !index.inheritedFrom)
  if (!base?.definition.schema) return { ...schema, baseSchemaRef: undefined, ancestorIds: undefined, inheritedDroppedFields: undefined, retainedDeclarations: undefined, properties, indexes }
  const parent = base.definition.schema
  return {
    ...schema, baseSchemaRef: { id: base.definition.id }, ancestorIds: [...parent.ancestorIds ?? [], base.definition.id],
    inheritedDroppedFields: [...parent.inheritedDroppedFields ?? [], ...(parent.droppedFieldIds ?? []).map(fieldId => ({ fieldId, inheritedFrom: base.definition.id }))].sort((a, b) => a.fieldId.localeCompare(b.fieldId)),
    retainedDeclarations: structuredClone(parent.retainedDeclarations),
    properties: [...parent.properties.map(field => ({ ...structuredClone(field), backfillFromFieldId: undefined, inheritedFrom: field.inheritedFrom || base.definition.id })), ...properties],
    indexes: [...(parent.indexes ?? []).map(index => ({ ...structuredClone(index), inheritedFrom: index.inheritedFrom || base.definition.id })), ...indexes],
  }
}

export function SchemaInheritanceEditor({ schema, schemaId, schemas, locked, disabled, allowAbstractChange = false, allowReparent = false, onChange }: {
  schema: Schema; schemaId: string; schemas: DefinitionRecord[]; locked: boolean; disabled: boolean; allowAbstractChange?: boolean; allowReparent?: boolean; onChange: (value: Schema) => void
}) {
  const candidates = schemas.filter(item => item.definition.id !== schemaId && item.status === 'active' && item.definition.schema?.mode === 'schema_2_db'
    && item.definition.schema.storageLayout === 'single' && !item.definition.schema.storageBinding && !item.definition.schema.ancestorIds?.includes(schemaId))
  const base = schemas.find(item => item.definition.id === schema.baseSchemaRef?.id)
  const inherited = schema.properties.filter(field => field.inheritedFrom)
  return <section className="schema-inheritance" aria-label="模型继承">
    <div className="model-section-heading"><div><h3>模型继承</h3><p className="muted">复用父模型的属性与索引；每条记录仍属于自己的具体模型。</p></div></div>
    <div className="form-grid"><label>父模型<select className="field" value={schema.baseSchemaRef?.id ?? ''} disabled={locked && !allowReparent || disabled || !!schema.storageBinding || schema.mode !== 'schema_2_db'}
      onChange={event => onChange(inheritSchema(schema, candidates.find(item => item.definition.id === event.target.value)))}>
      <option value="">不继承</option>
      {schema.baseSchemaRef && !candidates.some(item => item.definition.id === schema.baseSchemaRef!.id) && <option value={schema.baseSchemaRef.id}>{base?.definition.name ?? '当前父模型（目录不可见）'}</option>}
      {candidates.map(item => <option key={item.definition.id} value={item.definition.id}>{item.definition.name}{item.definition.schema?.abstract ? '（抽象模型）' : ''}</option>)}
    </select></label><label className="model-checkbox"><input type="checkbox" checked={!!schema.abstract} disabled={locked && !allowAbstractChange || disabled || !!schema.storageBinding || schema.mode !== 'schema_2_db'} onChange={event => onChange({ ...schema, abstract: event.target.checked || undefined })} />抽象模型：仅用于复用，不直接创建实例</label></div>
    {locked && <p className="muted">{allowReparent ? '更换父模型须单独保存草稿，再预览完整继承族。旧字段、索引及删除标记由服务端保留原始来源；保存后核对完整有效字段，不会自动删除旧列或按同名接管。' : allowAbstractChange ? '父模型保持不变。单独修改抽象设置后保存草稿，再预览继承族计划；转换为抽象模型时，直接实例、未处理导入或记录计算会阻断。' : '父模型和抽象设置已生效，当前不支持直接切换。'}</p>}
    {schema.baseSchemaRef && <p className="muted">已沿用 {inherited.length} 个属性。当前父链中的继承项在父模型维护，换父后的保留声明只读；子模型不能直接覆盖或删除。权限、流程和已有记录不随继承复制。</p>}
    {!!inherited.length && <details className="schema-inheritance-fields"><summary>核对继承属性与来源</summary><div className="table-wrap"><table aria-label="继承属性"><thead><tr><th>属性</th><th>类型</th><th>声明模型</th></tr></thead><tbody>{inherited.map(field => <tr key={field.id}><td>{field.name}</td><td>{field.dataType}</td><td>{schemas.find(item => item.definition.id === field.inheritedFrom)?.definition.name ?? field.inheritedFrom}</td></tr>)}</tbody></table></div></details>}
    {!!schema.inheritedDroppedFields?.length && <details className="schema-inheritance-fields"><summary>查看继承的永久删除标记</summary><p className="muted">以下字段标识已由声明模型删除，不能在此模型或后代重新使用。标记由服务端生成，只读展示。</p><div className="table-wrap"><table aria-label="继承的永久删除标记"><thead><tr><th>字段 ID</th><th>声明模型</th></tr></thead><tbody>{schema.inheritedDroppedFields.map(field => <tr key={field.fieldId}><td><code>{field.fieldId}</code></td><td>{schemas.find(item => item.definition.id === field.inheritedFrom)?.definition.name ?? field.inheritedFrom}</td></tr>)}</tbody></table></div></details>}
    {!!schema.retainedDeclarations?.length && <details className="schema-inheritance-fields"><summary>核对换父后保留的声明</summary><p className="muted">保留原字段、索引和永久删除标识的来源。以下内容只读，不会降为普通本地字段；删除标识不能复用。</p><div className="table-wrap"><table aria-label="换父保留的声明"><thead><tr><th>类型与 ID</th><th>原声明模型</th><th>保留模型</th></tr></thead><tbody>{schema.retainedDeclarations.map(item => <tr key={`${item.kind}:${item.id}`}><td>{item.kind === 'field' ? '字段' : item.kind === 'index' ? '索引' : '永久删除标记'}<br /><code>{item.id}</code></td><td>{schemas.find(entry => entry.definition.id === item.declaredBy)?.definition.name ?? item.declaredBy}</td><td>{item.retainedBy === schemaId ? '本模型' : schemas.find(entry => entry.definition.id === item.retainedBy)?.definition.name ?? item.retainedBy}</td></tr>)}</tbody></table></div></details>}
  </section>
}
