import type { Definition, DefinitionRecord, Kind, Property, Schema } from '../../lib/types'
import { newProperty } from './PropertyEditor'
import { languageLabels, validEntrypoint } from '../../lib/runtime-language'
import { draftText, parseFieldValue } from '../query/query'
import { validateRouting } from './lifecycle-routing'
import { validateRelationCalculation } from './relation-calculation'
import { validateQualityRules } from './quality-rules'

export const MAX_SCHEMA_PROPERTIES = 100
export const MAX_SCHEMA_INDEXES = 32
export const MAX_LIFECYCLE_STAGES = 20
export const MAX_LIFECYCLE_TRANSITIONS = 40
export const MAX_LIFECYCLE_NAME = 64

export const kindLabels: Record<Kind, string> = {
  schema: '对象模型', enum: '枚举', link: '关系', action: '动作', function: '函数',
}

export const kindDescriptions: Record<Kind, string> = {
  schema: '用业务属性描述对象，管理数据结构与索引。',
  enum: '维护稳定的业务编码与用户可见标签。',
  link: '通过正反方向连接已经生效的对象模型。',
  action: '编写动作的独立 Python、JavaScript 或 Go 源码，或绑定已发布的函数。',
  function: '维护函数签名，编写 Python、JavaScript 或 Go 计算或有明确范围的事务写入。',
}

export function newDefinition(kind: Kind, categoryId = '', groupId = ''): Definition {
  const definition: Definition = { id: '', tenantId: '', categoryId, groupId, kind, name: '', description: '' }
  if (kind === 'schema') definition.schema = { mode: 'schema_2_db', storageLayout: 'single', properties: [newProperty()], indexes: [] }
  if (kind === 'enum') definition.enum = { values: [{ code: '', label: '', deprecated: false }] }
  if (kind === 'link') definition.link = { sourceSchemaId: '', targetSchemaId: '', forwardName: '', reverseName: '', cardinality: '1:N', onDelete: 'restrict' }
  if (kind === 'action') definition.action = { input: [], output: [], sideEffects: 'none' }
  if (kind === 'function') definition.function = { input: [], output: [], sideEffects: 'none' }
  return definition
}

function lifecycleKey(name: string) {
  return name.normalize('NFC').trim().toLocaleLowerCase()
}

export function validateLifecycle(schema: Schema): string | undefined {
  const lifecycle = schema.lifecycle
  if (!lifecycle) return undefined
  if (schema.storageBinding) return '外部映射模型不支持记录流程。'
  const stages = lifecycle.stages ?? []
  if (stages.length === 0 || stages.length > MAX_LIFECYCLE_STAGES) return `记录流程需要 1–${MAX_LIFECYCLE_STAGES} 个阶段。`
  const stageIds = new Set<string>(), stageNames = new Set<string>()
  for (const stage of stages) {
    if (!stage.id || stageIds.has(stage.id)) return '阶段缺少稳定标识或标识重复，请重新添加该阶段。'
    stageIds.add(stage.id)
    const name = stage.name.trim()
    if (!name) return '请填写每个阶段的名称。'
    if (name.length > MAX_LIFECYCLE_NAME) return `阶段名称不能超过 ${MAX_LIFECYCLE_NAME} 个字符。`
    const key = lifecycleKey(name)
    if (stageNames.has(key)) return '阶段名称不能重复。'
    stageNames.add(key)
  }
  if (!stageIds.has(lifecycle.initialStageId)) return '请选择一个已声明的初始阶段。'
  const transitions = lifecycle.transitions ?? []
  if (transitions.length > MAX_LIFECYCLE_TRANSITIONS) return `流转不能超过 ${MAX_LIFECYCLE_TRANSITIONS} 条。`
  const transitionIds = new Set<string>(), transitionNames = new Set<string>()
  for (const transition of transitions) {
    if (!transition.id || transitionIds.has(transition.id)) return '流转缺少稳定标识或标识重复，请重新添加该流转。'
    transitionIds.add(transition.id)
    const name = transition.name.trim()
    if (!name) return '请填写每条流转的名称。'
    if (name.length > MAX_LIFECYCLE_NAME) return `流转名称不能超过 ${MAX_LIFECYCLE_NAME} 个字符。`
    const key = lifecycleKey(name)
    if (transitionNames.has(key)) return '流转名称不能重复。'
    transitionNames.add(key)
    if (!stageIds.has(transition.from) || !stageIds.has(transition.to) || transition.from === transition.to) return '每条流转必须连接两个不同的已声明阶段。'
  }
  for (const stage of stages) {
    const approval = stage.approval
    if (!approval) continue
    const selectors = [approval.assignee, approval.assigneeRoleId, approval.assigneeUserGroupId].filter(Boolean)
    if (selectors.length !== 1 || !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(selectors[0]!) || stage.id === lifecycle.initialStageId) return '审批阶段需指定一个有效的账号、角色或用户组标识，且不能作为初始阶段。'
    if (approval.mode && !['any', 'all'].includes(approval.mode)) return '审批通过方式须为会签或或签。'
    const after = approval.reminderAfterMinutes ?? 0, every = approval.reminderEveryMinutes ?? 0, limit = approval.reminderLimit ?? 0
    if (![after, every, limit].every(Number.isInteger) || (limit === 0 ? after !== 0 || every !== 0 : limit < 1 || limit > 20 || after < 5 || after > 10080 || !((limit === 1 && every === 0) || every >= 5 && every <= 10080))) return '自动催办等待及间隔须为5分钟至7天，次数为1至20；关闭时须清空计划。'
    if (approval.approveTransitionId === approval.returnTransitionId || [approval.approveTransitionId, approval.returnTransitionId].some(id => !transitions.some(move => move.id === id && move.from === stage.id))) return '审批通过与退回须选择两条不同的本阶段流转。'
  }
  return validateRouting(schema)
}

function validateProperties(properties: Property[], title: string): string | undefined {
  const names = new Set<string>()
  for (const property of properties) {
    const name = property.name.normalize('NFC').trim().toLocaleLowerCase()
    if (!name) return `请填写${title}的业务名称。`
    if (names.has(name)) return `${title}中存在重复的业务名称。`
    names.add(name)
    if (property.dataType === 'decimal' && (!Number.isInteger(property.precision) || !Number.isInteger(property.scale ?? 0) || property.precision! < 1 || property.precision! > 38 || (property.scale ?? 0) < 0 || (property.scale ?? 0) > property.precision!)) return '小数总位数须为 1–38，小数位须在 0 与总位数之间。'
    if (property.enumId && property.dataType !== 'string') return '枚举绑定只支持短文本属性。'
    if (property.default !== undefined) {
      if (property.default === null) {
        if (!property.nullable) return `${property.name}：非空属性不能使用 NULL 默认值。`
      } else {
        if (typeof property.default !== (property.dataType === 'boolean' ? 'boolean' : 'string')) return `${property.name}：默认值类型不合法。`
        try { parseFieldValue(property, draftText(property.default)) } catch (cause) { return cause instanceof Error ? cause.message : '默认值不合法。' }
        if (property.enumId && property.enumValues && !property.enumValues.some((value) => value.code === property.default && !value.deprecated)) return `${property.name}：请选择有效的枚举默认值。`
      }
    }
  }
}

export function validateDefinition(definition: Definition): string | undefined {
  if (!definition.name.trim()) return '请填写业务名称。'
  if (!definition.categoryId || !definition.groupId) return '请选择分类和分组。'
  if (definition.schema) {
    const schema = definition.schema
    const binding = schema.storageBinding
    if (schema.mode !== 'schema_2_db' && schema.mode !== 'db_2_schema') return '请选择已支持的建模方向。'
    if (schema.mode === 'db_2_schema' && !binding) return '数据库为准的模型必须绑定数据源与主表。'
    if (binding) {
      if (!binding.dataSourceId || !binding.table.trim() || !binding.idColumn?.trim()) return '请完整配置主数据源、主表名称和对象主键列。'
      const sqlite = binding.dataSourceId.startsWith('sqlite:')
      if (sqlite && (schema.mode !== 'db_2_schema' || binding.namespace && binding.namespace !== 'main' || binding.tenantColumn || schema.storageLayout !== 'single' || schema.indexes?.length)) return 'SQLite 仅支持 main 单表反向映射，不能指定租户列或业务索引。'
      const sources = new Set([`${binding.dataSourceId}/${binding.namespace ?? ''}/${binding.table}`])
      for (const property of schema.properties) {
        const mapping = property.mapping
        if (!mapping?.dataSourceId || !mapping.column.trim()) return `请配置属性“${property.name || '未命名属性'}”的数据源与映射列。`
        const sameSource = mapping.dataSourceId === binding.dataSourceId
        const sameTable = sameSource && (!mapping.table || mapping.table === binding.table) && (!mapping.namespace || mapping.namespace === binding.namespace)
        if (sqlite && (!sameTable || mapping.tenantColumn || mapping.keyColumn && mapping.keyColumn !== binding.idColumn || !['int64', 'text'].includes(property.dataType))) return 'SQLite 仅支持主表中的整数和文本属性。'
        if (!sqlite && mapping.dataSourceId.startsWith('sqlite:')) return 'SQLite 不能作为跨来源属性的数据源。'
        if (!sameTable) {
          if (!mapping.table?.trim() || !mapping.keyColumn?.trim()) return `属性“${property.name || '未命名属性'}”的其他来源须填写来源表与唯一关联键列。`
          if (!property.nullable) return `跨来源属性“${property.name || '未命名属性'}”必须允许空值。`
        }
        sources.add(`${mapping.dataSourceId}/${mapping.namespace ?? (sameSource ? binding.namespace ?? '' : '')}/${mapping.table || binding.table}`)
      }
      if (sources.size > 8) return '一个对象最多绑定 8 张来源表。'
    } else if (schema.properties.some((property) => property.mapping)) return '属性映射需要先配置对象的主数据源与主表。'
    if ((schema.baseSchemaRef || schema.abstract) && (binding || schema.mode !== 'schema_2_db')) return '继承与抽象模型当前仅支持平台托管存储。'
    if (definition.schema.properties.length === 0 && !schema.abstract && !schema.baseSchemaRef) return '对象模型至少需要一个属性。'
    if (definition.schema.properties.length > MAX_SCHEMA_PROPERTIES) return `对象模型最多支持 ${MAX_SCHEMA_PROPERTIES} 个属性。`
    if ((definition.schema.indexes?.length ?? 0) > MAX_SCHEMA_INDEXES) return `对象模型最多支持 ${MAX_SCHEMA_INDEXES} 个索引。`
    const propertyError = validateProperties(definition.schema.properties, '属性')
    if (propertyError) return propertyError
    for (const field of schema.properties) {
      if (!field.calculation) continue
      const rel = field.calculation.expression.relation
      if (rel) {
        if (binding || schema.mode !== 'schema_2_db') return '跨关系汇总仅支持平台托管模型。'
        const error = validateRelationCalculation(field.calculation)
        if (error) return `${field.name}：${error}`
        continue
      }
      if (binding || schema.mode !== 'schema_2_db' || field.calculation.expression.args.length !== 2 ||
        field.calculation.expression.args.some(({ fieldId }) => !fieldId || !schema.properties.some((arg) =>
          arg.id === fieldId && !arg.calculation && (arg.dataType === 'int64' || arg.dataType === 'decimal')))) {
        return `请为“${field.name}”选择两个已保存的数值属性。`
      }
    }
    const names = new Set<string>()
    for (const index of definition.schema.indexes ?? []) {
      if (!index.name.trim()) return '请填写索引名称。'
      const name = index.name.trim().normalize('NFC').toLocaleLowerCase()
      if (names.has(name)) return '索引名称不能重复。'
      names.add(name)
      if (index.fieldIds.length < 1 || index.fieldIds.length > 2 || new Set(index.fieldIds).size !== index.fieldIds.length || index.fieldIds.some((id) => !definition.schema!.properties.some((property) => property.id && property.id === id))) return '每个索引请选择 1–2 个不同的已保存属性。'
      if (index.fieldIds.some((id) => schema.properties.some((property) => property.id === id && property.calculation))) return '计算属性不支持索引。'
      if (index.type === 'fulltext' && (schema.storageLayout !== 'single' || index.unique || index.fieldIds.length !== 1 || !schema.properties.some(field => field.id === index.fieldIds[0] && ['string', 'text', 'longtext'].includes(field.dataType) && !field.calculation && !field.fileKind && !field.deprecated))) return '全文索引需要单表模型的一个普通文本属性；外部来源仅支持MySQL。'
      if (index.type === 'fulltext' && binding && schema.properties.some(field => !field.mapping || field.mapping.dataSourceId !== binding.dataSourceId || field.mapping.table && field.mapping.table !== binding.table || field.mapping.namespace && binding.namespace && field.mapping.namespace !== binding.namespace)) return '外部全文检索仅支持所有属性映射到同一主表。'
      if (index.type !== 'fulltext' && index.fieldIds.some((id) => schema.properties.some((property) => property.id === id && (property.dataType === 'text' || property.dataType === 'longtext')))) return '长文本和超长文本属性不支持普通索引或唯一索引。'
    }
    const qualityError = validateQualityRules(schema)
    if (qualityError) return qualityError
    const lifecycleError = validateLifecycle(schema)
    if (lifecycleError) return lifecycleError
  }
  if (definition.enum) {
    if (definition.enum.values.length === 0) return '枚举至少需要一个业务值。'
    const codes = new Set<string>()
    for (const value of definition.enum.values) {
      if (!value.code || value.code.trim() !== value.code || value.code.length > 128) return '枚举编码须为 1–128 个字符，首尾不能有空格。'
      if (codes.has(value.code)) return '枚举业务编码不能重复。'
      codes.add(value.code)
      if (!value.label.trim()) return '请填写每个枚举值的显示标签。'
    }
  }
  if (definition.link && (!definition.link.sourceSchemaId || !definition.link.targetSchemaId)) return '请选择关系两端的已生效对象模型。'
  if (definition.link?.topology) {
    const link = definition.link
    if (link.storageBinding?.mode !== 'managed' || link.sourceSchemaId !== link.targetSchemaId) return '树与有向无环图需要同一对象模型两端和平台托管关系存储。'
    if (link.topology === 'tree' && !['1:N', '1:1'].includes(link.cardinality)) return '树关系要求子端最多一个父节点。'
  }
  if (definition.action?.targetSchemaIds && (definition.action.targetSchemaIds.length > 32 || new Set(definition.action.targetSchemaIds).size !== definition.action.targetSchemaIds.length || definition.action.targetSchemaIds.some((id) => !id.trim() || id.trim() !== id))) return '关联对象最多选择 32 个，且不能重复或为空。'
  for (const callable of [definition.action, definition.function]) {
    if (!callable) continue
    const error = validateProperties(callable.input ?? [], '输入参数') ?? validateProperties(callable.output ?? [], '输出参数')
    if (error) return error
    if (callable.functionId && callable.artifactRef) return '实现函数与产物引用不能同时配置。'
    if (callable.sideEffects !== 'dataWrite' && callable.dataWrite?.length) return '仅写入业务数据的定义允许声明写入范围。'
    if (callable.sideEffects === 'dataWrite') {
      if (!callable.dataWrite?.length || callable.dataWrite.length > 32) return '业务写入须声明 1–32 个对象及允许操作。'
      const schemas = new Set<string>()
      for (const item of callable.dataWrite) {
        const id = item.linkId ?? item.schemaId ?? ''
        if ((!!item.linkId && !!item.schemaId) || !id.trim() || id.trim() !== id || schemas.has(id.toLowerCase())) return '写入目标不能为空或重复。'
        schemas.add(id.toLowerCase())
        if (!item.operations.length || item.operations.length > 4 || new Set(item.operations).size !== item.operations.length || item.operations.some((name) => !(item.linkId ? ['create', 'delete'] : ['create', 'update', 'delete', 'upsert']).includes(name))) return '每个写入对象须选择不重复的创建、更新、删除或创建更新操作。'
      }
    }
    if (callable.runtime) {
      if (callable.sideEffects === 'externalWrite') return '源码尚不支持修改外部系统。'
      if (callable.artifactRef) return '源码与产物引用不能同时配置。'
      if (callable.functionId) return '独立源码与绑定函数不能同时配置。'
      if (!['python', 'javascript', 'go'].includes(callable.runtime.language)) return '当前仅支持 Python、JavaScript、Go 运行器。'
      if (!callable.runtime.source.trim() || callable.runtime.source.includes('\0') || new TextEncoder().encode(callable.runtime.source).length > 65536) return '请填写源码，最多 64 KiB，不能包含空字符。'
      if (!validEntrypoint(callable.runtime.language, callable.runtime.entrypoint)) return `${languageLabels[callable.runtime.language]} 入口须为普通函数名，最多 64 个字母、数字或下划线，不使用关键字、保留入口或双下划线前缀。`
      if (!Number.isInteger(callable.runtime.timeoutSeconds) || callable.runtime.timeoutSeconds < 1 || callable.runtime.timeoutSeconds > 30) return '执行超时须为 1–30 秒的整数。'
    }
  }
}

export function activeEntries(entries: DefinitionRecord[], kind: Kind): DefinitionRecord[] {
  return entries.filter((entry) => entry.definition.kind === kind && (entry.status === 'active' || entry.hasCurrent))
}

export function cloneDefinition(definition: Definition): Definition {
  return structuredClone(definition)
}
