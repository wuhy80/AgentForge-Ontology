import { expect, it } from 'vitest'
import { parseMigrationReport } from './migrationReport'

const sha256 = 'a'.repeat(64)
const target = { url: 'https://example.test', tenant: 't', category: 'c', groupId: 'g', groupName: '默认' }
const preview = { previewOnly: true, sha256, sourceSha256: 'b'.repeat(64), target, steps: [] }
const result = { previewOnly: false, sha256, completed: 3 }

it('读取迁移预览中的枚举、整族追加、组合关系与发布影响', () => {
  const steps = [
    { name: '状态', kind: 'enum', action: 'create', values: [{ code: 'ok', label: '正常' }] },
    { name: '图书', kind: 'schema', action: 'append', properties: [{ name: '标记', dataType: 'string' }],
      enumBindings: [{ field: '标记', enum: '状态' }], familyMembers: [{ name: '图书' }, { name: '期刊' }], storageEffect: '整族暂停读写' },
    { name: '收录', kind: 'link', action: 'create', link: { source: { name: '图书' }, target: { name: '章节' }, requiredOwner: true, cascadeDeleteParts: true } },
  ]
  const report = parseMigrationReport('\uFEFF' + JSON.stringify({ ...preview, steps }))
  if (!report.previewOnly) throw new Error('未返回迁移预览')
  expect(report.target).toEqual(target)
  expect(report.steps[0].detail).toContain('ok（正常）')
  expect(report.steps[1]).toMatchObject({ storageEffect: '整族暂停读写', detail: '标记（string）；标记 引用枚举 状态；整族涉及 图书、期刊' })
  expect(report.steps[2].detail).toContain('图书 → 章节')
  expect(report.steps[2].detail).toContain('强制归属')
  expect(report.steps[2].detail).toContain('级联删除部件')
})

it('接受空计划和执行结果', () => {
  expect(parseMigrationReport(JSON.stringify(preview))).toEqual(preview)
  expect(parseMigrationReport(JSON.stringify(result))).toEqual(result)
})

it.each([
  null, { ...result, completed: -1 }, { ...result, completed: 1.5 }, { ...result, completed: 1001 },
  { ...result, sha256: 'invalid' }, { ...result, steps: [] }, { ...preview, completed: 0 },
  { ...preview, target: { ...target, url: 'https://user:password@example.test' } },
  { ...preview, steps: Array(1001).fill({}) }, { ...preview, steps: [{ kind: 'link', action: 'append', name: '收录' }] },
  { ...preview, steps: [{ kind: 'schema', action: 'append', name: '图书', properties: [null] }] },
])('拒绝不受支持或不完整的报告 #%#', input => {
  expect(() => parseMigrationReport(JSON.stringify(input))).toThrow('迁移报告格式无效')
})

it('按 UTF-8 字节计量预算，解析失败不回显原始内容', () => {
  expect(() => parseMigrationReport('书'.repeat(3_000_000))).toThrow('8 MiB')
  expect(() => parseMigrationReport('{"secret":')).toThrow(/^迁移报告格式无效/)
})
