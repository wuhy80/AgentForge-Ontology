import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) for (const mode of ['all', 'any']) {
  test(`审批进度与办理 ${mode} ${width}px ${theme}`, async ({ page }) => {
    const fixture = await ontologyFixture(page)
    const model = fixture.current.find(item => item.definition.id === 'notes')!
    model.definition.schema!.lifecycle = { initialStageId: 'draft', stages: [{ id: 'draft', name: '草稿' }, { id: 'review', name: '审核中' }, { id: 'done', name: '已完成' }] }
    let decided = false
    const calls: unknown[] = []
    await page.route('**/api/data/**', async route => {
      const path = new URL(route.request().url()).pathname
      const reply = (json: unknown) => route.fulfill({ json })
      if (path === '/api/data/query/context') return reply({ models: [{ schemaId: 'notes', name: '笔记', fields: [{ id: 'notes-title', name: '标题', dataType: 'text', searchable: true }] }] })
      if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
      if (path === '/api/data/search') return reply({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'row', fields: [{ fieldId: 'notes-title', name: '标题', fragments: [{ text: '审批演示', match: true }] }] }], hasMore: false })
      if (path === '/api/data/schemas/notes/write-capabilities') return reply({ schemaId: 'notes', operations: [] })
      if (path === '/api/data/schemas/notes/instances/row') return reply({ id: 'row', schemaId: 'notes', etag: 'row', values: { 'notes-title': '审批演示' } })
      if (path === '/api/data/schemas/notes/instances/row/lifecycle') return reply({ stages: model.definition.schema!.lifecycle!.stages, stageId: decided && mode === 'any' ? 'done' : 'review', transitions: [], history: [], approvals: decided && mode === 'any' ? [] : [{ id: 'task', mode, pending: decided ? 1 : 2, approved: decided ? 1 : 0, canDecide: !decided }] })
      if (path === '/api/data/schemas/notes/instances/row/approvals/task') {
        expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
        calls.push(route.request().postDataJSON()); decided = true
        return route.fulfill({ status: 204 })
      }
      return route.fallback()
    })
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/#query')
    await page.getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '全文检索', exact: true }).click()
    await page.getByLabel('关键词').fill('审批')
    await page.getByRole('button', { name: '搜索', exact: true }).click()
    await page.getByRole('button', { name: '笔记 · 打开记录', exact: true }).click()
    const panel = page.getByRole('region', { name: '记录流程', exact: true })
    await expect(panel.getByText(`${mode === 'all' ? '会签' : '或签'} · 已通过 0 人 · 待办理 2 人`)).toBeVisible()
    await panel.getByLabel('审批意见').fill('已核对')
    const approve = panel.getByRole('button', { name: '通过', exact: true })
    await approve.focus(); await expect(approve).toBeFocused(); await page.keyboard.press('Enter')
    if (mode === 'all') await expect(panel.getByText('会签 · 已通过 1 人 · 待办理 1 人')).toBeVisible()
    else await expect(panel.getByText('已完成', { exact: true })).toBeVisible()
    expect(calls).toEqual([{ decision: 'approve', note: '已核对' }])
    await expect(panel.getByRole('button', { name: '通过', exact: true })).toHaveCount(0)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await panel.screenshot({ path: `.cache/approval-${mode}-${width}-${theme}.png` })
    expect(fixture.unexpected).toEqual([])
    expect(fixture.errors).toEqual([])
  })
}
