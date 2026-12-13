import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`委托撤回与受托办理 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const model = fixture.current.find(item => item.definition.id === 'notes')!
  model.definition.schema!.lifecycle = { initialStageId: 'review', stages: [{ id: 'review', name: '审批' }] }
  const delegateId = '00000000-0000-4000-8000-000000000001'
  let mode: 'initial' | 'granted' | 'revoked' | 'decided' = 'initial'
  let asDelegate = false
  const events: { id: string; operation: string; delegateId: string; note: string; expiresAt: string; at: string }[] = []
  await page.route('**/api/data/**', async route => {
    const path = new URL(route.request().url()).pathname
    const reply = (json: unknown) => route.fulfill({ json })
    if (path === '/api/data/query/context') return reply({ models: [{ schemaId: 'notes', name: '笔记', fields: [{ id: 'notes-title', name: '标题', dataType: 'text', searchable: true }] }] })
    if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
    if (path === '/api/data/search') return reply({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'row', fields: [{ fieldId: 'notes-title', name: '标题', fragments: [{ text: '委托演示', match: true }] }] }], hasMore: false })
    if (path.endsWith('/write-capabilities')) return reply({ schemaId: 'notes', operations: [] })
    if (path === '/api/data/schemas/notes/instances/row') return reply({ id: 'row', schemaId: 'notes', etag: 'row', values: { 'notes-title': '委托演示' } })
    if (path.endsWith('/row/lifecycle')) return reply({ stages: model.definition.schema!.lifecycle!.stages, stageId: 'review', transitions: [], history: [], approvals: mode === 'decided' ? [] : [{ id: 'task', etag: mode, canDecide: mode !== 'granted' || asDelegate, canDelegate: mode !== 'granted', canRevokeDelegation: mode === 'granted' && !asDelegate, delegateId: mode === 'granted' ? delegateId : undefined, delegateUntil: events.at(-1)?.expiresAt }] })
    if (path.endsWith('/approvals/task/delegations')) {
      if (route.request().method() === 'GET') return reply({ data: [...events].reverse(), hasMore: false })
      const body = route.request().postDataJSON()
      expect(route.request().headers()['if-match']).toBe(`"${mode}"`)
      expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
      expect(body.idempotencyKey).toMatch(/^[0-9a-f-]{36}$/)
      events.push({ ...body, id: body.idempotencyKey, delegateId, expiresAt: body.expiresAt ?? events.at(-1)!.expiresAt, at: new Date().toISOString() })
      mode = body.operation === 'grant' ? 'granted' : 'revoked'
      return reply({ approvalId: 'task', etag: mode })
    }
    if (path.endsWith('/approvals/task') && route.request().method() === 'PUT') {
      expect(route.request().headers()['if-match']).toBe('"granted"')
      expect(route.request().postDataJSON().decision).toBe('approve')
      mode = 'decided'
      return route.fulfill({ status: 204 })
    }
    return route.fallback()
  })
  await page.setViewportSize({ width, height: 900 }); await page.goto('/#query')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('button', { name: '全文检索', exact: true }).click()
  await page.getByLabel('关键词').fill('委托'); await page.getByRole('button', { name: '搜索', exact: true }).click()
  await page.getByRole('button', { name: '笔记 · 打开记录', exact: true }).click()
  const panel = page.getByRole('region', { name: '记录流程', exact: true })
  async function grant() {
    await panel.getByRole('button', { name: '委托办理', exact: true }).click()
    const dialog = page.getByRole('dialog', { name: '委托办理', exact: true })
    await dialog.getByLabel('受托人 UUID').fill(delegateId)
    await dialog.getByLabel('委托说明').fill('休假期间代办')
    await dialog.getByRole('button', { name: '确认委托', exact: true }).focus()
    await expect(dialog.getByRole('button', { name: '确认委托', exact: true })).toBeFocused()
    await dialog.screenshot({ path: `.cache/delegation-${width}-${theme}.png` })
    await page.keyboard.press('Enter')
    await expect(dialog).toHaveCount(0)
  }
  await grant()
  await expect(panel.getByRole('button', { name: '通过', exact: true })).toHaveCount(0)
  await panel.getByRole('button', { name: '撤回委托', exact: true }).click()
  const revoke = page.getByRole('dialog', { name: '撤回委托', exact: true })
  await revoke.getByLabel('撤回说明').fill('恢复本人办理')
  await revoke.getByRole('button', { name: '确认撤回', exact: true }).click()
  await expect(panel.getByRole('button', { name: '通过', exact: true })).toBeVisible()
  await grant()
  asDelegate = true
  await panel.getByRole('button', { name: '刷新流程', exact: true }).click()
  await panel.getByRole('button', { name: '通过', exact: true }).click()
  await expect(panel.getByRole('button', { name: '通过', exact: true })).toHaveCount(0)
  expect(events.map(event => event.operation)).toEqual(['grant', 'revoke', 'grant'])
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
