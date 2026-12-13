import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Property } from '../src/lib/types'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`变更历史与删除恢复 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const schema = fixture.current.find(item => item.definition.id === 'notes')!
  const properties = [{ id: 'notes-title', name: '标题', dataType: 'text' }, { id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 3 }]
  schema.definition.schema!.properties = properties as Property[]
  let deleted = false
  let current = { id: 'row', schemaId: 'notes', etag: 'before', values: { 'notes-title': '历史演示', amount: '9007199254740993.002' } }
  const calls: { body: { fieldIds: string[]; idempotencyKey: string }; match?: string; absent?: string }[] = []
  const original = { id: 'original', operation: 'update', actorId: '示例用户', createdAt: '2026-12-13T01:00:00Z', changedFieldIds: ['notes-title', 'amount'] }
  const removal = { id: 'removal', operation: 'delete', actorId: '示例用户', createdAt: '2026-12-13T02:00:00Z', changedFieldIds: ['notes-title', 'amount'] }
  await page.route('**/api/data/**', async route => {
    const request = route.request(), path = new URL(request.url()).pathname
    const reply = (json: unknown, status = 200) => route.fulfill({ json, status })
    if (path === '/api/data/capabilities') return reply({ backend: 'mysql', maxPageSize: 100, maxSortFields: 1, operations: ['query'], links: true, recordHistory: true, recordHistoryRestore: true })
    if (path === '/api/data/query/context') return reply({ models: [{ schemaId: 'notes', name: '笔记', fields: properties.map(field => ({ ...field, searchable: field.id === 'notes-title' })) }] })
    if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
    if (path === '/api/data/search') return reply({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'row', fields: [{ fieldId: 'notes-title', name: '标题', fragments: [{ text: '历史演示', match: true }] }] }], hasMore: false })
    if (path === '/api/data/schemas/notes/write-capabilities') return reply({ schemaId: 'notes', operations: ['update', 'delete'].map(name => ({ name, allowed: true, writeFields: ['*'] })), fields: properties })
    if (path === '/api/data/schemas/notes/instances/row') {
      if (request.method() === 'DELETE') { deleted = true; return route.fulfill({ status: 204 }) }
      return deleted ? reply({ code: 'not_found', message: '实例不存在' }, 404) : reply(current)
    }
    if (path.endsWith('/row/history')) return reply({ data: deleted ? [removal, original] : [original], hasMore: false, deleted, currentEtag: deleted ? undefined : current.etag })
    if (path.endsWith('/history/original') || path.endsWith('/history/removal')) {
      const entry = path.endsWith('/removal') ? removal : original
      return reply({ entry, fields: properties, deleted, currentEtag: deleted ? undefined : current.etag,
        changes: [{ fieldId: 'notes-title', before: '较早标题', after: '历史演示' }, { fieldId: 'amount', before: '9007199254740993.001', after: current.values.amount }],
        restoreChanges: [
          { fieldId: 'notes-title', ...(deleted ? {} : { before: current.values['notes-title'] }), after: deleted ? '历史演示' : '较早标题', restorable: true },
          { fieldId: 'amount', ...(deleted ? {} : { before: current.values.amount }), after: '9007199254740993.001', restorable: true },
        ] })
    }
    if (path.endsWith('/restore')) {
      const body = request.postDataJSON()
      calls.push({ body, match: request.headers()['if-match'], absent: request.headers()['if-none-match'] })
      expect(request.headers()['x-csrf-token']).toBe('fixture-csrf')
      const recreated = deleted
      deleted = false
      current = { ...current, etag: recreated ? 'recreated' : 'restored', values: { 'notes-title': '历史演示', amount: '9007199254740993.001' } }
      return reply({ instance: current, restoredRevisionId: recreated ? 'removal' : 'original', recreated })
    }
    return route.fallback()
  })
  await page.setViewportSize({ width, height: 950 }); await page.goto('/#query')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('button', { name: '全文检索', exact: true }).click()
  await page.getByLabel('关键词').fill('历史'); await page.getByRole('button', { name: '搜索', exact: true }).click()
  await page.getByRole('button', { name: '笔记 · 打开记录', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '实例详情' })
  let panel = dialog.getByRole('region', { name: '变更历史' })
  await panel.getByRole('button', { name: '查看历史', exact: true }).click()
  await panel.getByRole('button', { name: /^修改/ }).click()
  await panel.getByRole('checkbox', { name: '标题', exact: true }).uncheck()
  await panel.getByRole('button', { name: '恢复所选字段', exact: true }).click()
  await panel.getByRole('button', { name: '取消恢复', exact: true }).focus(); await page.keyboard.press('Tab')
  await expect(panel.getByRole('button', { name: '确认恢复', exact: true })).toBeFocused()
  await dialog.screenshot({ path: `.cache/history-${width}-${theme}.png` })
  await page.keyboard.press('Enter')
  await expect(dialog.getByText('实例已按历史恢复', { exact: true })).toBeVisible()
  expect(calls[0]).toMatchObject({ body: { fieldIds: ['amount'] }, match: '"before"' })
  await dialog.getByRole('button', { name: '删除实例', exact: true }).click()
  await dialog.getByRole('button', { name: '确认删除', exact: true }).click()
  await expect(dialog.getByText('实例已删除，可在下方查看变更历史。', { exact: true })).toBeVisible()
  panel = dialog.getByRole('region', { name: '变更历史' })
  await panel.getByRole('button', { name: '查看历史', exact: true }).click()
  await panel.getByRole('button', { name: /^删除/ }).click()
  await panel.getByRole('button', { name: '恢复已删除记录', exact: true }).click()
  await dialog.screenshot({ path: `.cache/history-recreate-${width}-${theme}.png` })
  await panel.getByRole('button', { name: '确认恢复', exact: true }).click()
  await expect(dialog.getByText('实例已按历史恢复', { exact: true })).toBeVisible()
  expect(calls[1]).toMatchObject({ body: { fieldIds: ['amount', 'notes-title'] }, absent: '*' })
  expect(calls[1].match).toBeUndefined()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
