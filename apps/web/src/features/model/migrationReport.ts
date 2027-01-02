export const MAX_MIGRATION_REPORT_BYTES = 8 * 1024 * 1024
type MigrationStep = {
  name: string
  kind: 'enum' | 'schema' | 'link'
  action: 'create' | 'append'
  storageEffect?: string
  detail: string
}
export type MigrationReport =
  | { previewOnly: true; sha256: string; sourceSha256: string; steps: MigrationStep[]
      target: { url: string; tenant: string; category: string; groupId: string; groupName: string } }
  | { previewOnly: false; sha256: string; completed: number }

function invalid(): never {
  throw new Error('迁移报告格式无效，请选择 ontology_migrate 输出的预览或执行结果 JSON。')
}
function object(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) invalid()
  return value as Record<string, unknown>
}
function label(value: unknown): string {
  if (typeof value !== 'string' || !value.trim() || value.length > 2048) invalid()
  return value
}
function digest(value: unknown): string {
  if (typeof value !== 'string' || !/^[0-9a-f]{64}$/.test(value)) invalid()
  return value
}
function list(value: unknown, limit: number) {
  if (!Array.isArray(value) || value.length > limit) invalid()
  return value.map(object)
}
function fields(value: unknown) {
  return list(value, 128).map(field => `${label(field.name)}（${label(field.dataType)}）`).join('、')
}
function step(row: Record<string, unknown>): MigrationStep {
  const { kind, action } = row
  if (action !== 'create' && action !== 'append') invalid()
  const name = label(row.name)
  const storageEffect = row.storageEffect === undefined ? undefined : label(row.storageEffect)
  const details: string[] = []
  if (kind === 'enum') {
    const values = list(row.values, 1024)
    if (!values.length) invalid()
    details.push(values.map(item => `${label(item.code)}（${label(item.label)}）`).join('、'))
  } else if (kind === 'schema') {
    if (row.parentBinding) details.push(`继承自${label(object(row.parentBinding).name)}`)
    details.push(fields(row.properties) || '无新增本地字段')
    if (row.enumBindings) {
      for (const ref of list(row.enumBindings, 128)) details.push(`${label(ref.field)} 引用枚举 ${label(ref.enum)}`)
    }
    if (row.familyMembers) details.push(`整族涉及 ${list(row.familyMembers, 32).map(item => label(item.name)).join('、')}`)
  } else if (kind === 'link' && action === 'create') {
    const link = object(row.link)
    details.push(`${label(object(link.source).name)} → ${label(object(link.target).name)}`)
    if (link.context) details.push(`上下文 ${label(object(link.context).name)}`)
    if (link.properties) details.push(fields(link.properties))
    if (link.requiredOwner) details.push('强制归属，未归属的部件会阻止发布')
    if (link.cascadeDeleteParts) details.push('允许后续显式级联删除部件，发布后不可更改')
  } else invalid()
  return { name, kind, action, storageEffect, detail: details.filter(Boolean).join('；') }
}

// 仅投影本地报告供阅读。报告内给出的摘要不构成执行授权。
export function parseMigrationReport(text: string): MigrationReport {
  if (text.length > MAX_MIGRATION_REPORT_BYTES || new TextEncoder().encode(text).length > MAX_MIGRATION_REPORT_BYTES) {
    throw new Error('迁移报告不能超过 8 MiB。')
  }
  let parsed: unknown
  try { parsed = JSON.parse(text.replace(/^\uFEFF/, '')) } catch { invalid() }
  const report = object(parsed)
  const sha256 = digest(report.sha256)
  if (report.previewOnly === false) {
    const { completed } = report
    if (Object.keys(report).length !== 3 || typeof completed !== 'number' || !Number.isInteger(completed) || completed < 0 || completed > 1000) invalid()
    return { previewOnly: false, sha256, completed }
  }
  if (report.previewOnly !== true || 'completed' in report) invalid()
  const target = object(report.target)
  const url = label(target.url)
  let address: URL
  try { address = new URL(url) } catch { invalid() }
  if (!['http:', 'https:'].includes(address.protocol) || address.username || address.password || address.search || address.hash) invalid()
  return {
    previewOnly: true, sha256, sourceSha256: digest(report.sourceSha256),
    target: { url, tenant: label(target.tenant), category: label(target.category), groupId: label(target.groupId), groupName: label(target.groupName) },
    steps: list(report.steps, 1000).map(step),
  }
}
