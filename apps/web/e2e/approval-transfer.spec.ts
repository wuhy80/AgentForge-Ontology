import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) {
  test(`审批转派与轨迹 ${width}px ${theme}`, async ({ page }) => {
    const fixture = await ontologyFixture(page)
    const model = fixture.current.find(item => item.definition.id === 'notes')!
    model.definition.schema!.lifecycle = { initialStageId: 'draft', stages: [{ id: 'draft', name: '草稿' }, { id: 'review', name: '审核中' }] }
    let transferred = false
    let completed = false
    const assignee = '00000000-0000-4000-8000-000000000001'
    const calls: { assignee: string; note: string; idempotencyKey: string }[] = []
    await page.route('**/api/data/**', async route => {
      const path = new URL(route.request().url()).pathname
      const reply = (json: unknown) => route.fulfill({ json })
      if (path === '/api/data/query/context') return reply({ models: [{ schemaId: 'notes', name: '笔记', fields: [{ id: 'notes-title', name: '标题', dataType: 'text', searchable: true }] }] })
      if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
      if (path === '/api/data/search') return reply({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'row', fields: [{ fieldId: 'notes-title', name: '标题', fragments: [{ text: '转派演示', match: true }] }] }], hasMore: false })
      if (path === '/api/data/schemas/notes/write-capabilities') return reply({ schemaId: 'notes', operations: [] })
      if (path === '/api/data/schemas/notes/instances/row') return reply({ id: 'row', schemaId: 'notes', etag: 'row', values: { 'notes-title': '转派演示' } })
      if (path.endsWith('/row/lifecycle')) return reply({ stages: model.definition.schema!.lifecycle!.stages, stageId: 'review', transitions: [], history: [], approvals: completed ? [] : [{ id: 'task', etag: transferred ? 'next' : 'before', mode: 'all', pending: 2, canDecide: !transferred, canTransfer: !transferred }] })
      if (path.endsWith('/row/approvals')) return reply({ data: [{ id: 'task', etag: 'done', assignee, state: 'approved', submittedAt: '2026-12-13T00:00:00Z' }] })
      if (path.endsWith('/approvals/task/transfer')) {
        expect(route.request().headers()['if-match']).toBe('"before"')
        expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
        calls.push(route.request().postDataJSON()); transferred = true
        return reply({ approvalId: 'task', assignee, etag: 'next' })
      }
      if (path.endsWith('/approvals/task/transfers')) return reply({ data: transferred ? [{ id: 'event', actor: 'author', fromAssignee: 'author', toAssignee: assignee, note: '工作交接', at: '2026-12-13T00:00:00Z' }] : [], hasMore: false })
      return route.fallback()
    })
    await page.setViewportSize({ width, height: 900 }); await page.goto('/#query')
    await page.getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '全文检索', exact: true }).click()
    await page.getByLabel('关键词').fill('转派'); await page.getByRole('button', { name: '搜索', exact: true }).click()
    await page.getByRole('button', { name: '笔记 · 打开记录', exact: true }).click()
    const panel = page.getByRole('region', { name: '记录流程', exact: true })
    await panel.getByRole('button', { name: '转派', exact: true }).click()
    await expect(page.getByRole('dialog', { name: '转派审批', exact: true })).toBeVisible()
    await page.keyboard.press('Escape')
    await expect(panel).toBeVisible()
    await panel.getByRole('button', { name: '转派', exact: true }).click()
    const dialog = page.getByRole('dialog', { name: '转派审批', exact: true })
    await dialog.getByLabel('新办理人 UUID').fill(assignee)
    await dialog.getByLabel('转派说明').fill('工作交接')
    await page.keyboard.press('Tab'); await expect(dialog.getByRole('button', { name: '确认转派', exact: true })).toBeFocused()
    await dialog.screenshot({ path: `.cache/transfer-${width}-${theme}.png` })
    await page.keyboard.press('Enter')
    await expect(dialog).toHaveCount(0)
    await expect(panel.getByRole('button', { name: '转派', exact: true })).toHaveCount(0)
    expect(calls).toHaveLength(1); expect(calls[0]).toMatchObject({ assignee, note: '工作交接' }); expect(calls[0].idempotencyKey).toMatch(/^[0-9a-f-]{36}$/)
    completed = true
    await panel.getByRole('button', { name: '刷新流程', exact: true }).click()
    await panel.getByRole('button', { name: '查看审批记录', exact: true }).click()
    await panel.getByRole('button', { name: '查看第1项转派轨迹', exact: true }).click()
    await expect(page.getByRole('dialog', { name: '转派轨迹', exact: true }).getByText('工作交接', { exact: true })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
  })
}
