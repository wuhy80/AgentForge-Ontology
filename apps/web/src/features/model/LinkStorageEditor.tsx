import { useEffect, useId, useState } from 'react'
import { sqliteForeignKeyLabel } from './link-storage-label'
import { ArrowRight, Database, LoaderCircle } from 'lucide-react'
import type { ApiClient } from '../../lib/api'
import type { MappingSource, DefinitionRecord, Link, LinkStorageBinding, SourceColumn, SourceTableInfo } from '../../lib/types'

// HTTP development origins may not expose crypto.randomUUID.
function newPropertyId() {
  if (crypto.randomUUID) return crypto.randomUUID()
  const bytes = crypto.getRandomValues(new Uint8Array(16))
  bytes[6] = (bytes[6] & 15) | 64
  bytes[8] = (bytes[8] & 63) | 128
  const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('')
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join('-')
}

export function validateLinkStorage(link: Link, schemas: DefinitionRecord[], requiredOwnerLocked = false, publishedCascade?: boolean): string | undefined {
  const binding = link.storageBinding
  if (publishedCascade !== undefined && !!link.cascadeDeleteParts !== publishedCascade) return '级联删除部件只可在新建组合关系时设置，发布后不能更改。'
  if (link.cascadeDeleteParts && link.composition !== true) return '级联删除部件只能用于平台托管的组合归属关系。'
  if (requiredOwnerLocked && !link.requiredOwner) return '已生效的强制归属不能通过编辑关闭，请重新勾选或重新读取当前定义。'
  if (link.requiredOwner && link.composition !== true) return '强制归属只能用于组合归属关系。'
  if (link.composition && (binding?.mode !== 'managed' || !['1:1', '1:N'].includes(link.cardinality) || link.onDelete !== 'restrict'
    || link.temporal || link.ordered || link.topology || link.contextSchemaId)) return '组合归属需要一对一或一对多的平台关系，不能同时设置拓扑、顺序、上下文或有效时间。'
  if (link.temporal && (binding?.mode !== 'managed' || link.ordered || link.topology || link.contextSchemaId)) return '有效时间需要普通平台关系，不支持成员顺序、拓扑或业务上下文。'
  if (link.ordered && (binding?.mode !== 'managed' || link.topology || link.contextSchemaId)) return '有序成员需要普通平台关系，以每个来源对象作为顺序范围。'
  const names = link.properties?.map(field => field.name.trim().normalize().toLowerCase()) ?? []
  if (names.length && binding?.mode !== 'managed') return '关系属性只适用于平台关联表。'
  if (names.includes('') || new Set(names).size !== names.length) return '请填写不重复的关系属性名称。'
  if (binding?.dataSourceId?.startsWith('sqlite:') && binding.mode !== 'foreign_key') return 'SQLite 仅支持外键映射。'
  if (binding?.dataSourceId?.startsWith('sqlite:') && !['1:N', 'N:1'].includes(link.cardinality)) return 'SQLite 外键仅支持一对多或多对一。'
  if (!binding) return
  const source = schemas.find((entry) => entry.definition.id === link.sourceSchemaId)?.definition.schema
  const target = schemas.find((entry) => entry.definition.id === link.targetSchemaId)?.definition.schema
  // Catalog visibility is independent of runtime access; the server validates
  // existing bindings when an endpoint is absent from this authorized catalog.
  if (source && target) {
    if (binding.mode === 'managed' && (source.storageBinding || target.storageBinding)) return '平台关系表要求两端对象均使用平台默认存储。'
    const from = source.storageBinding?.dataSourceId
    const to = target.storageBinding?.dataSourceId
    if ((from?.startsWith('sqlite:') || to?.startsWith('sqlite:')) && (binding.mode !== 'foreign_key' || from !== to || from !== binding.dataSourceId)) return 'SQLite 仅支持同一来源的外键映射。'
    if (binding.mode !== 'managed' && (!from || !to)) return '外部关系要求两端对象均绑定外部数据源。'
    if (binding.mode === 'foreign_key' && (from !== to || from !== binding.dataSourceId)) return '外键映射要求两端对象使用同一个数据源。'
    if (binding.mode === 'junction' && binding.dataSourceId && binding.dataSourceId !== from && binding.dataSourceId !== to) return '请选择任一端对象的数据源作为关系数据源。'
  }
  if (binding.mode === 'managed') return
  if (!binding.dataSourceId) return '请选择关系数据源。'
  if (binding.mode === 'junction') {
    if (!binding.table || !binding.sourceColumn || !binding.targetColumn) return '请选择关联表及来源、目标两端的关联列。'
    if (binding.sourceColumn === binding.targetColumn) return '关联表的来源列与目标列必须不同。'
  } else {
    if (!binding.foreignKeyColumn || !binding.foreignKeySide) return '请选择持有外键的一端及外键列。'
    if (binding.foreignKeySide === 'source' && !['1:1', 'N:1'].includes(link.cardinality) || binding.foreignKeySide === 'target' && !['1:1', '1:N'].includes(link.cardinality)) return '外键方向与关系基数不匹配；多对多关系请使用关联表。'
  }
}

export function LinkStorageEditor({ api, link, schemas, locked, topologyLocked = locked, requiredOwnerLocked = topologyLocked && !!link.requiredOwner, publishedCascade, active, onChange, onSources, onSqliteSource }: {
  api: ApiClient
  link: Link
  schemas: DefinitionRecord[]
  locked: boolean
  topologyLocked?: boolean
  requiredOwnerLocked?: boolean
  publishedCascade?: boolean
  active: boolean
  onChange: (link: Link) => void
  onSources?: () => void
  onSqliteSource?: (source?: MappingSource) => void
}) {
  const binding = link.storageBinding
  const source = schemas.find((entry) => entry.definition.id === link.sourceSchemaId)?.definition
  const target = schemas.find((entry) => entry.definition.id === link.targetSchemaId)?.definition
  const sourceStorage = source?.schema?.storageBinding
  const targetStorage = target?.schema?.storageBinding
  const [sources, setSources] = useState<MappingSource[]>([])
  const [tables, setTables] = useState<SourceTableInfo[]>([])
  const [columns, setColumns] = useState<SourceColumn[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const foreignStorage = binding?.foreignKeySide === 'target' ? targetStorage : sourceStorage
  const inspectedTable = binding?.mode === 'foreign_key' ? foreignStorage?.table : binding?.table
  const inspectedNamespace = binding?.mode === 'foreign_key' ? foreignStorage?.namespace : binding?.namespace
  const ownerHint = useId()
  const cascadeHint = useId()
  const validation = validateLinkStorage(link, schemas, requiredOwnerLocked, publishedCascade)
  const dataSource = sources.find((item) => item.id === binding?.dataSourceId)
  const sqlite = sourceStorage?.dataSourceId.startsWith('sqlite:') || targetStorage?.dataSourceId.startsWith('sqlite:')
  const sqliteSource = sources.find(item => item.driver === 'sqlite' && item.id === sourceStorage?.dataSourceId && item.id === targetStorage?.dataSourceId
    && (binding?.mode !== 'foreign_key' || item.id === binding.dataSourceId))
  const foreignKeyLabel = sqlite ? sqliteForeignKeyLabel('映射对象表中的外键', sqliteSource) : '映射对象表中的外键（只读）'
  const crossSource = !!sourceStorage && !!targetStorage && sourceStorage.dataSourceId !== targetStorage.dataSourceId

  useEffect(() => {
    if (!onSqliteSource || !sqliteSource) return
    onSqliteSource(sqliteSource)
    return () => onSqliteSource(undefined)
  }, [onSqliteSource, sqliteSource])

  useEffect(() => {
    if (!active || (locked && !sqlite) || (!sqlite && (!binding || binding.mode === 'managed'))) return
    const controller = new AbortController()
    if (sqlite) setSources([])
    api.listDataSources(controller.signal, true).then((items) => { if (!controller.signal.aborted) setSources(items) })
      .catch((cause: unknown) => { if (!controller.signal.aborted) setError(cause instanceof Error ? cause.message : '数据源目录读取失败') })
    return () => controller.abort()
  }, [api, active, locked, sqlite, binding?.mode]) // eslint-disable-line react-hooks/exhaustive-deps

  useEffect(() => {
    setTables([]); setColumns([]); setError('')
    if (!active || locked || !binding?.dataSourceId || binding.mode === 'managed') return
    const controller = new AbortController()
    setLoading(true)
    const read = binding.mode === 'junction'
      ? api.listSourceTables(binding.dataSourceId, binding.namespace, controller.signal).then((items) => { if (!controller.signal.aborted) setTables(items) })
      : Promise.resolve()
    read.catch((cause: unknown) => { if (!controller.signal.aborted) setError(cause instanceof Error ? cause.message : '表目录读取失败') })
      .finally(() => { if (!controller.signal.aborted) setLoading(false) })
    return () => controller.abort()
  }, [api, active, locked, binding?.mode, binding?.dataSourceId, binding?.namespace])

  useEffect(() => {
    setColumns([])
    if (!active || locked || !binding?.dataSourceId || !inspectedTable) return
    const controller = new AbortController()
    api.inspectSourceTable(binding.dataSourceId, inspectedTable, inspectedNamespace, controller.signal).then((table) => {
      if (!controller.signal.aborted) setColumns(table.columns.filter(column => !binding.dataSourceId?.startsWith('sqlite:') || column.dataType === 'int64'))
    }).catch((cause: unknown) => { if (!controller.signal.aborted) setError(cause instanceof Error ? cause.message : '列目录读取失败') })
    return () => controller.abort()
  }, [api, active, locked, binding?.dataSourceId, inspectedTable, inspectedNamespace])

  function update(patch: Partial<LinkStorageBinding>) { if (binding) onChange({ ...link, storageBinding: { ...binding, ...patch } }) }
  function chooseMode(mode: string) {
    if (mode !== 'managed' && (link.composition || link.requiredOwner || link.cascadeDeleteParts)) {
      setError('请先关闭组合归属，再切换存储方式。')
      return
    }
    if (mode !== 'managed' && (link.properties?.length || link.ordered || link.temporal)) {
      setError(link.temporal ? '请先关闭关系有效时间，再切换存储方式。' : '请先移除关系属性并关闭有序成员，再切换存储方式。')
      return
    }
    setError('')
    const dataSourceId = sourceStorage?.dataSourceId === targetStorage?.dataSourceId ? sourceStorage?.dataSourceId : undefined
    onChange({ ...link, topology: mode === 'managed' ? link.topology : undefined, contextSchemaId: mode === 'managed' ? link.contextSchemaId : undefined, storageBinding: !mode ? undefined : mode === 'managed' ? { mode } : mode === 'junction'
      ? { mode, dataSourceId, namespace: dataSourceId ? sourceStorage?.namespace : undefined, table: '', sourceColumn: '', targetColumn: '' }
      : { mode: 'foreign_key', dataSourceId, foreignKeySide: link.cardinality === '1:N' ? 'target' : 'source', foreignKeyColumn: '' } })
  }
  const properties = link.properties ?? []
  function changeProperties(next: typeof properties) {
    setError('')
    onChange({ ...link, properties: next.length ? next : undefined })
  }
  function columnOptions(current?: string) {
    return <><option value="">选择物理列</option>{current && !columns.some((column) => column.name === current) && <option value={current}>{current}</option>}{columns.map((column) => <option key={column.name} value={column.name}>{column.name} · {column.databaseType}</option>)}</>
  }

  return <section className="model-link-storage" aria-label="关系存储映射">
    <div className="model-section-heading"><div><h3><Database size={17} />关系存储与查询</h3><p className="muted">指定关系事实保存在哪里，发布后可在数据探索中正向或反向查询。</p></div>{onSources && <button type="button" className="button subtle" onClick={onSources}>数据源配置<ArrowRight size={14} /></button>}</div>
    <div className="form-grid">
      <label>关系存储方式<select className="field" aria-label="关系存储方式" disabled={locked} value={binding?.mode ?? ''} onChange={(event) => chooseMode(event.target.value)}><option value="">仅维护关系定义</option><option value="managed" disabled={sqlite}>平台关联表（可维护关系）</option><option value="junction" disabled={sqlite}>映射已有的关联表（只读）</option><option value="foreign_key" disabled={sqlite && (crossSource || (sqliteSource?.sqliteWritable && !sqliteSource.sqliteLinkWrites) || !sourceStorage || !targetStorage)}>{foreignKeyLabel}</option></select></label>
      {binding?.mode === 'managed' && <label className="model-checkbox model-span-full">
        <input type="checkbox" checked={!!link.composition} disabled={topologyLocked || !!link.requiredOwner || !!link.cascadeDeleteParts || !!link.topology || !!link.temporal || !!link.ordered
          || (!link.composition && !['1:1', '1:N'].includes(link.cardinality))}
          onChange={event => { setError(''); onChange({ ...link, composition: event.target.checked || undefined }) }} />组合归属（来源为整体，目标为部件）
      </label>}
      {link.composition && <p className="muted model-storage-explanation model-span-full">每个部件最多归属一个整体，所有组合关系共同检查循环。发布后组合归属锁定。</p>}
      {(link.composition || link.requiredOwner) && <>
        <label className="model-checkbox model-span-full">
          <input type="checkbox" checked={!!link.requiredOwner} aria-describedby={ownerHint}
            disabled={link.requiredOwner ? requiredOwnerLocked : !!validateLinkStorage({ ...link, requiredOwner: true }, schemas)}
            onChange={event => { setError(''); onChange({ ...link, requiredOwner: event.target.checked || undefined }) }} />强制归属（部件必须有整体）
        </label>
        <p className="muted model-storage-explanation model-span-full" id={ownerHint}>
          声明生效后，本租户该模型的每个部件必须恰有一个整体。指向该模型的任一托管组合关系均可满足。
          {link.requiredOwner
            ? '发布和恢复时，若已有部件缺少整体，或组合约束没有根，校验将失败。解除归属时须在同一事务内重新指定整体或删除部件。支持跨关系转移。'
            : '未勾选时，其他生效关系仍可能要求该模型的部件必须有整体。'}
          {requiredOwnerLocked ? '已发布的声明不能通过编辑关闭。停用仅解除本关系的声明。' : '发布后不能通过编辑关闭。'}
        </p>
      </>}
      {(link.composition || link.cascadeDeleteParts) && <>
        <label className="model-checkbox model-span-full">
          <input type="checkbox" checked={!!link.cascadeDeleteParts} aria-describedby={cascadeHint}
            disabled={topologyLocked || (!link.cascadeDeleteParts && !!validateLinkStorage({ ...link, cascadeDeleteParts: true }, schemas))}
            onChange={event => { setError(''); onChange({ ...link, cascadeDeleteParts: event.target.checked || undefined }) }} />允许级联删除部件
        </label>
        <p className="muted model-storage-explanation model-span-full" id={cascadeHint}>
          仅新建时可设置，发布后锁定。每一级组合关系都须开启。请从根对象的实例详情预览并单独确认，普通删除仍受关联限制。
        </p>
      </>}
      {binding?.mode === 'managed' && !topologyLocked && !['1:1', '1:N'].includes(link.cardinality) && <p className="muted">使用组合归属需先将关系基数设为一对一或一对多。</p>}
      {binding?.mode === 'managed' && <label className="model-checkbox">
        <input type="checkbox" checked={!!link.ordered} disabled={topologyLocked || !!link.topology || !!link.temporal || !!link.composition}
          onChange={event => onChange({ ...link, ordered: event.target.checked || undefined })} />按来源对象维护成员顺序
      </label>}
      {link.ordered && <p className="muted">每个来源对象保存独立的成员顺序。发布后可在关联数据中插入、上移或下移成员。</p>}
      {binding?.mode === 'managed' && <label className="model-checkbox">
        <input type="checkbox" checked={!!link.temporal} disabled={topologyLocked || !!link.composition || !!link.ordered || !!link.topology || !!link.contextSchemaId}
          onChange={event => onChange({ ...link, temporal: event.target.checked || undefined })} />记录关系有效时间
      </label>}
      {link.temporal && <p className="muted">每条关系填写生效时间，可留空失效时间。生效时刻包含在区间内，失效时刻不包含；可查询当前或指定时点的关系。发布后此选项锁定。</p>}
      {link.sourceSchemaId === link.targetSchemaId && source?.schema && !sourceStorage && <label>关系拓扑
        <select className="field" disabled={topologyLocked || !!link.composition || !!link.ordered || !!link.temporal || binding?.mode !== 'managed'} value={link.topology ?? ''}
          onChange={(event) => onChange({ ...link, topology: (event.target.value || undefined) as Link['topology'], contextSchemaId: event.target.value ? link.contextSchemaId : undefined })}>
          <option value="">普通关系</option><option value="tree" disabled={!['1:N', '1:1'].includes(link.cardinality)}>树（单父）</option><option value="dag">有向无环图</option>
        </select>
      </label>}
      {link.topology && <label>业务上下文模型<select className="field" disabled={topologyLocked} value={link.contextSchemaId ?? ''} onChange={event => onChange({ ...link, contextSchemaId: event.target.value || undefined })}>
        <option value="">整个关系共用拓扑</option>
        {link.contextSchemaId && !schemas.some(item => item.definition.id === link.contextSchemaId) && <option value={link.contextSchemaId}>已绑定模型</option>}
        {schemas.filter(item => item.definition.schema?.mode === 'schema_2_db' && !item.definition.schema.storageBinding).map(item => <option key={item.definition.id} value={item.definition.id}>{item.definition.name}</option>)}
      </select></label>}
      {binding?.mode === 'junction' && crossSource
        ? <label>关系数据源<select aria-label="关系数据源" className="field" disabled={locked} value={binding.dataSourceId ?? ''} onChange={(event) => {
          const id = event.target.value
          const storage = id === sourceStorage.dataSourceId ? sourceStorage : id === targetStorage.dataSourceId ? targetStorage : undefined
          update({ dataSourceId: id || undefined, namespace: storage?.namespace, table: '', sourceColumn: '', targetColumn: '', tenantColumn: undefined })
        }}>
          <option value="">选择关联表所在的数据源</option>
          {[{ storage: sourceStorage, role: '来源端' }, { storage: targetStorage, role: '目标端' }].map(({ storage, role }) => {
            const item = sources.find((entry) => entry.id === storage.dataSourceId)
            return <option key={storage.dataSourceId} value={storage.dataSourceId} disabled={!!item && (!item.enabled || !['mysql', 'postgresql'].includes(item.driver))}>{role} · {item?.name ?? storage.dataSourceId}</option>
          })}
        </select></label>
        : binding && binding.mode !== 'managed' && <label>关系数据源<input className="field" readOnly value={dataSource?.name ?? (binding.dataSourceId ? '继承两端对象的主数据源' : '请先配置端点数据源')} /></label>}
      {binding?.mode === 'junction' && <>
        <label>关联表命名空间<input className="field" disabled={locked} value={binding.namespace ?? ''} onChange={(event) => update({ namespace: event.target.value || undefined, table: '', sourceColumn: '', targetColumn: '' })} placeholder="使用数据源默认命名空间" /></label>
        <label>关联表{loading && <LoaderCircle size={13} className="model-spin" />}<select className="field" aria-label="关联表" disabled={locked || loading || !binding.dataSourceId} value={binding.table ? JSON.stringify([binding.namespace ?? '', binding.table]) : ''} onChange={(event) => {
          const [namespace, table] = event.target.value ? JSON.parse(event.target.value) as string[] : ['', '']
          update({ namespace: namespace || undefined, table, sourceColumn: '', targetColumn: '', tenantColumn: undefined })
        }}><option value="">选择已有表</option>{binding.table && !tables.some((table) => table.name === binding.table && table.namespace === (binding.namespace ?? '')) && <option value={JSON.stringify([binding.namespace ?? '', binding.table])}>{binding.table}</option>}{tables.map((table) => <option key={`${table.namespace}.${table.name}`} value={JSON.stringify([table.namespace, table.name])}>{table.namespace ? `${table.namespace}.` : ''}{table.name}</option>)}</select></label>
        <label>来源对象关联列<select className="field" aria-label="来源对象关联列" disabled={locked || !binding.table} value={binding.sourceColumn ?? ''} onChange={(event) => update({ sourceColumn: event.target.value })}>{columnOptions(binding.sourceColumn)}</select></label>
        <label>目标对象关联列<select className="field" aria-label="目标对象关联列" disabled={locked || !binding.table} value={binding.targetColumn ?? ''} onChange={(event) => update({ targetColumn: event.target.value })}>{columnOptions(binding.targetColumn)}</select></label>
        <label>关联表租户列<select className="field" aria-label="关联表租户列" disabled={locked || !binding.table} value={binding.tenantColumn ?? ''} onChange={(event) => update({ tenantColumn: event.target.value || undefined })}><option value="">专属数据源可留空</option>{binding.tenantColumn && !columns.some((column) => column.name === binding.tenantColumn) && <option value={binding.tenantColumn}>{binding.tenantColumn}</option>}{columns.map((column) => <option key={column.name} value={column.name}>{column.name}</option>)}</select></label>
      </>}
      {binding?.mode === 'foreign_key' && <>
        <label>持有外键的对象<select className="field" aria-label="持有外键的对象" disabled={locked} value={binding.foreignKeySide ?? 'source'} onChange={(event) => update({ foreignKeySide: event.target.value as 'source' | 'target', foreignKeyColumn: '' })}><option value="source">来源对象：{source?.name || '未选择'}</option><option value="target">目标对象：{target?.name || '未选择'}</option></select></label>
        <label>外键所在表<input className="field" readOnly value={foreignStorage ? [foreignStorage.namespace, foreignStorage.table].filter(Boolean).join('.') : '先配置对象主表'} /></label>
        <label>外键列<select className="field" aria-label="外键列" disabled={locked || !foreignStorage} value={binding.foreignKeyColumn ?? ''} onChange={(event) => update({ foreignKeyColumn: event.target.value })}>{columnOptions(binding.foreignKeyColumn)}</select></label>
      </>}
    </div>
    {binding?.mode === 'managed' && (!topologyLocked || properties.length > 0) && <section aria-label="关系属性">
      <div className="model-section-heading">
        <div><h3>关系属性 · {properties.length}/16</h3>
          <p className="muted">{topologyLocked ? '已发布的属性结构只读。' : '用于记录数量、职责等关联信息。所有能查看关系的用户均可读取，发布后结构锁定。'}</p>
        </div>
        {!topologyLocked && <button type="button" className="button" disabled={properties.length >= 16}
          onClick={() => changeProperties([...properties, { id: newPropertyId(), name: '', dataType: 'string' }])}>添加关系属性</button>}
      </div>
      {properties.map((property, index) => {
        function updateProperty(patch: Partial<typeof property>) {
          changeProperties(properties.map(item => item.id === property.id ? { ...item, ...patch } : item))
        }
        return <div className="link-property-row" key={property.id}>
          <label>属性名称<input aria-label={`关系属性${index + 1}名称`} className="field" maxLength={128} disabled={topologyLocked}
            value={property.name} onChange={event => updateProperty({ name: event.target.value })} /></label>
          <label>类型<select aria-label={`关系属性${index + 1}类型`} className="field" disabled={topologyLocked} value={property.dataType}
            onChange={event => updateProperty({ dataType: event.target.value as typeof property.dataType })}>
            <option value="string">短文本</option><option value="int64">整数</option><option value="decimal">小数</option><option value="boolean">布尔</option>
          </select></label>
          {!topologyLocked && <button type="button" className="button subtle" aria-label={`移除关系属性${index + 1}`}
            onClick={() => changeProperties(properties.filter(item => item.id !== property.id))}>移除</button>}
        </div>
      })}
    </section>}
    <div className="model-link-diagram" aria-label="关系映射示意"><span><strong>{source?.name || '来源对象'}</strong><small>{sourceStorage ? `${sourceStorage.table}.${sourceStorage.idColumn || 'id'}` : '平台对象主键'}</small></span><ArrowRight size={18} /><span><strong>{!binding ? '尚未连接关系数据' : binding.mode === 'managed' ? '平台关系表' : binding.mode === 'junction' ? binding.table || '选择关联表' : `${binding.foreignKeySide === 'target' ? target?.name || '目标' : source?.name || '来源'}.${binding.foreignKeyColumn || '选择外键列'}`}</strong><small>{binding?.mode === 'junction' ? `${binding.sourceColumn || '来源列'} → ${binding.targetColumn || '目标列'}` : link.forwardName || '正向关系'}</small></span><ArrowRight size={18} /><span><strong>{target?.name || '目标对象'}</strong><small>{targetStorage ? `${targetStorage.table}.${targetStorage.idColumn || 'id'}` : '平台对象主键'}</small></span></div>
    <p className="muted model-storage-explanation">{!binding ? '当前只有关系定义，发布不会创建关系数据，不能查询关联实例。选择存储方式后才能连接实际数据。' : binding.mode === 'managed' ? '发布时由平台创建关系表；在数据探索中添加或移除对象之间的关系。正反向查询共用同一份关系事实，并执行两端对象权限。' : crossSource && binding.mode === 'junction' ? '跨源关联表可放在任一端的 MySQL 或 PostgreSQL 来源。两端可分别使用 int64 或 UUID 主键。发布时会检查对应列和双向索引。' : '读取已有数据库关系。发布会校验表列、租户隔离及基数所需的唯一约束。'}</p>
    {sqlite && <p className="muted model-storage-explanation">{!sqliteSource
      ? 'SQLite 仅支持同一来源的整数外键映射，关系基数须为一对多或多对一。'
      : !sqliteSource.sqliteWritable ? 'MySQL 和 PostgreSQL 平台均可映射同一只读 SQLite 来源的整数外键，仅支持一对多或多对一。'
      : sqliteSource.sqliteLinkWrites ? '将多端的整数外键映射为可写属性。两端完成写入初始化且用户获得相应权限后，创建记录时可关联已有对象，编辑时可改绑。可空外键可清空，删除前须解除所有关联。'
      : '允许写入的 SQLite 来源需另行开启 allowLinkWrites 才能映射关系。'}</p>}
    {!sqlite && binding?.mode === 'foreign_key' && <p className="muted">来源持有外键适用于多对一或一对一；目标持有外键适用于一对多或一对一；多对多请选择关联表。</p>}
    {validation && <div className="notice notice-error" role="alert">{validation}</div>}
    {error && <div className="notice notice-error" role="alert">{error}</div>}
  </section>
}
