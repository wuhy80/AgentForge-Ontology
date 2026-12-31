import type { Definition, DefinitionRecord, SchemaBundleSuggestion } from '../../lib/types'
import { kindLabels, newDefinition } from './model-helpers'

export interface BundleEntry {
  name: string
  kind: 'enum' | 'schema' | 'link'
  definition?: Definition
  issue?: string
}

function key(name: string) { return name.trim().normalize('NFC').toLowerCase() }

function validName(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && value.trim() === value &&
    [...value].length <= 128 && !/\p{Cc}/u.test(value)
}

function namedItems(value: unknown, max: number, min = 0): value is { name: string }[] {
  return Array.isArray(value) && value.length >= min && value.length <= max &&
    value.every(item => validName(item?.name)) && new Set(value.map(item => key(item.name))).size === value.length
}

// Validate the complete name graph before using any part in a form. A stale or
// malformed response must not turn an unresolved reference into a plain field.
export function isSchemaBundle(value: unknown): value is SchemaBundleSuggestion {
  if (!value || typeof value !== 'object') return false
  const { schemas, enums, links } = value as SchemaBundleSuggestion
  if (!namedItems(schemas, 6, 1) || !namedItems(enums, 6) || !namedItems(links, 12) ||
    !namedItems([...schemas, ...enums, ...links], 24)) return false
  const enumNames = new Set(enums.map(e => e.name))
  const schemaNames = new Set(schemas.map(s => s.name))
  return enums.every(({ items }) => Array.isArray(items) && items.length >= 1 && items.length <= 20 &&
      items.every(item => validName(item?.code) && new TextEncoder().encode(item.code).length <= 128 && validName(item.label)) &&
      new Set(items.map(item => item.code)).size === items.length &&
      new Set(items.map(item => key(item.label))).size === items.length) &&
    schemas.every(({ properties }) => namedItems(properties, 20, 1) && properties.every(field =>
      typeof field.required === 'boolean' && ['string', 'text', 'int64', 'decimal', 'boolean', 'timestamp'].includes(field.dataType) &&
      (field.enumName === undefined || (field.dataType === 'string' && enumNames.has(field.enumName))))) &&
    links.every(link => schemaNames.has(link.sourceName) && schemaNames.has(link.targetName) &&
      ['1:1', '1:N', 'N:1', 'N:M'].includes(link.cardinality))
}

export function bundleEntries(bundle: SchemaBundleSuggestion, form: Definition, records: DefinitionRecord[], tenantId: string): BundleEntry[] {
  const { categoryId, groupId } = form
  const empty = JSON.stringify(form) === JSON.stringify(newDefinition(form.kind, categoryId, groupId))
  const directory = records.filter(({ definition: d }) => d.tenantId === tenantId && d.categoryId === categoryId)
  const matching = (name: string) => directory.filter(({ definition: d }) => key(d.name) === key(name))

  function entry(kind: BundleEntry['kind'], name: string, fill: (d: Definition) => void): BundleEntry {
    const base = { kind, name }
    if (!categoryId || !tenantId) return { ...base, issue: '请先选择当前分类。' }
    if (!empty) return { ...base, issue: '已有编辑内容，请在空白新建表单中填入。' }
    if (matching(name).length) return { ...base, issue: '当前分类已有同名定义或草稿。' }
    const definition = newDefinition(kind, categoryId, groupId)
    definition.name = name
    try {
      fill(definition)
      return { ...base, definition }
    } catch (error) {
      if (error instanceof DependencyError) return { ...base, issue: error.message }
      throw error
    }
  }

  function resolve(kind: 'schema' | 'enum', name: string) {
    const matches = matching(name)
    const active = matches.find(record => record.status === 'active')?.definition
    if (matches.some(({ definition: d }) => d.kind !== kind || (active && active.id !== d.id))) {
      throw new DependencyError(`「${name}」存在同名冲突，请核对当前分类。`)
    }
    if (!active?.id || !active[kind]) throw new DependencyError(`请先发布${kindLabels[kind]}「${name}」，并确认在当前分类可见。`)
    if (active.schema?.abstract) throw new DependencyError(`抽象模型「${name}」不能作为关系端点。`)
    if (kind === 'enum') {
      const expected = bundle.enums.find(item => item.name === name)
      const values = active.enum?.values ?? []
      if (!expected || expected.items.some(item => !values.some(value =>
        !value.deprecated && value.code === item.code && value.label === item.label))) {
        throw new DependencyError(`「${name}」的生效编码或标签与建议不符，请核对枚举后再填入。`)
      }
    }
    return active.id
  }

  return [
    ...bundle.enums.map(({ name, items }) => entry('enum', name, d => {
      d.enum = { values: items.map(({ code, label }) => ({ code, label, deprecated: false })) }
    })),
    ...bundle.schemas.map(({ name, properties }) => entry('schema', name, d => {
      d.schema!.properties = properties.map(({ name, dataType, required, enumName }) => ({
        id: '', name, dataType, required, nullable: !required,
        ...(dataType === 'decimal' ? { precision: 18, scale: 2 } : {}),
        ...(enumName ? { enumId: resolve('enum', enumName) } : {}),
      }))
    })),
    ...bundle.links.map(({ name, sourceName, targetName, cardinality }) => entry('link', name, d => {
      d.link = {
        ...d.link!, cardinality, sourceSchemaId: resolve('schema', sourceName), targetSchemaId: resolve('schema', targetName),
        forwardName: name, reverseName: [...name].length <= 124 ? name + '（反向）' : name,
      }
    })),
  ]
}

class DependencyError extends Error {}
