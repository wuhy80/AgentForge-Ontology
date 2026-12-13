import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) {
  test(`提交人催办 ${width}px ${theme}`, async ({ page }) => {
    const fixture = await ontologyFixture(page)
    const model = fixture.current.find(item => item.definition.id === 'notes')!
    model.definition.schema!.lifecycle = { initialStageId: 'review', stages: [{ id: 'review', name: '会签' }] }
    let reminded = false
    await page.route('**/api/data/**', async route => {
      const path = new URL(route.request().url()).pathname
      const reply = (json: unknown) => route.fulfill({ json })
      if (path === '/api/data/query/context') return reply({ models: [{ schemaId: 'notes', name: '笔记', fields: [{ id: 'notes-title', name: '标题', dataType: 'text', searchable: true }] }] })
      if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
      if (path === '/api/data/search') return reply({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'row', fields: [{ fieldId: 'notes-title', name: '标题', fragments: [{ text: '催办演示', match: true }] }] }], hasMore: false })
      if (path.endsWith('/write-capabilities')) return reply({ schemaId: 'notes', operations: [] })
      if (path === '/api/data/schemas/notes/instances/row') return reply({ id: 'row', schemaId: 'notes', etag: 'row', values: { 'notes-title': '催办演示' } })
      if (path.endsWith('/row/lifecycle')) return reply({ stages: model.definition.schema!.lifecycle!.stages, stageId: 'review', transitions: [], history: [] })
      if (path.endsWith('/row/approvals')) return reply({ data: [{ id: 'task', etag: 'task-v1', assignee: '00000000-0000-4000-8000-000000000001', state: 'pending', submittedAt: '2026-12-13T00:00:00Z', canRemind: true, autoReminder: { status: 'active', sent: 1, limit: 3, canStop: true } }] })
      if (path.endsWith('/approvals/task/reminders/stop')) {
        expect(route.request().headers()['if-match']).toBe('"task-v1"')
        expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
        return route.fulfill({ status: 204 })
      }
      if (path.endsWith('/approvals/task/remind')) {
        expect(route.request().headers()['if-match']).toBe('"task-v1"')
        expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
        expect(route.request().postDataJSON().idempotencyKey).toMatch(/^[0-9a-f-]{36}$/)
        expect(reminded).toBe(false)
        reminded = true
        return reply({ id: 'notice', approvalId: 'task', at: '2026-12-13T00:00:00Z', nextAllowedAt: '2026-12-13T00:05:00Z' })
      }
      return route.fallback()
    })
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/#query')
    await page.getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '全文检索', exact: true }).click()
    await page.getByLabel('关键词').fill('催办')
    await page.getByRole('button', { name: '搜索', exact: true }).click()
    await page.getByRole('button', { name: '笔记 · 打开记录', exact: true }).click()
    const panel = page.getByRole('region', { name: '记录流程', exact: true })
    await panel.getByRole('button', { name: '查看审批记录', exact: true }).click()
    const remind = panel.getByRole('button', { name: '催办第1项审批', exact: true })
    await remind.focus()
    await expect(remind).toBeFocused()
    await page.keyboard.press('Enter')
    await expect(panel.getByText('已向当前办理人发送站内催办。')).toBeVisible()
    await expect(remind).toHaveCount(0)
    await expect(panel.getByText(/下次可催办/)).toBeVisible()
    await panel.scrollIntoViewIfNeeded()
    await page.screenshot({ path: `.cache/reminder-${width}-${theme}.png` })
    await panel.getByRole('button', { name: '停止第1项自动催办', exact: true }).click()
    await expect(panel.getByText('自动催办：已停止 · 已提醒 1/3 次')).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    expect(fixture.unexpected).toEqual([])
    expect(fixture.errors).toEqual([])
  })
}
