import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) {
  test(`实例级联删除预览、确认和回执 ${theme} ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    const state = await ontologyFixture(page)
    const fields = state.current.find(item => item.definition.id === 'notes')!.definition.schema!.properties
    const root = '/api/data/schemas/notes/instances/root'
    const calls: string[] = []
    let checked = 0, rejected = false, sameRequest = true, correctHeaders = true
    const confirmation = 'mock-confirmation-only'
    let key: string | undefined
    await page.route('**/api/data/**', async route => {
      const req = route.request(), path = new URL(req.url()).pathname
      const reply = (json: unknown, status = 200) => route.fulfill({ json, status })
      if (path === '/api/data/query/context') return reply({ models: [{ schemaId: 'notes', name: '笔记',
        fields: fields.map(field => ({ ...field, searchable: true })) }] })
      if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
      if (path === '/api/data/search') return reply({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'root',
        fields: [{ fieldId: 'notes-title', name: '标题', fragments: [{ text: '演示', match: true }] }] }], hasMore: false })
      if (path === '/api/data/schemas/notes/write-capabilities') return reply({ schemaId: 'notes',
        operations: ['update', 'delete'].map(name => ({ name, allowed: true, writeFields: ['*'] })), fields })
      if (path === root && req.method() === 'GET') return reply({ id: 'root', schemaId: 'notes', etag: 'before', values: { 'notes-title': '演示记录' } })
      if (!path.startsWith(root + '/cascade-delete')) return route.fallback()
      const step = path.slice((root + '/cascade-delete').length) || 'execute'
      calls.push(step)
      correctHeaders &&= req.method() === 'POST' && req.headers()['if-match'] === '"before"' && req.headers()['x-csrf-token'] === 'fixture-csrf'
      const body = req.postDataJSON()
      if (step === '/preview') {
        sameRequest &&= Object.keys(body).length === 0
        if (!rejected) {
          rejected = true
          return reply({ error: { code: 'blocked', message: '受限' } }, 409)
        }
        return reply({ confirmation, expiresAt: new Date(Date.now() + 300000).toISOString(), objectCount: 13, linkCount: 12, maxDepth: 1,
          objects: [{ schemaId: 'notes', id: 'root', depth: 0 }, ...Array.from({ length: 12 }, (_, i) => ({
            schemaId: 'parts', id: 'part-' + (i + 1), parentSchemaId: 'notes', parentId: 'root',
            linkId: 'contains', edgeId: 'edge-' + (i + 1), depth: 1,
          }))] })
      }
      sameRequest &&= Object.keys(body).length === 2 && body.confirmation === confirmation && !!body.idempotencyKey
      if (step === 'execute') {
        key = body.idempotencyKey
        return reply({ error: { code: 'unknown', message: '响应中断' } }, 503)
      }
      sameRequest &&= body.idempotencyKey === key
      if (!checked++) return reply({ status: 'not_found', committed: false })
      return reply({ status: 'committed', committed: true, replayed: true, objectCount: 13, linkCount: 12 })
    })
    await page.goto('/#query')
    await page.getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '全文检索', exact: true }).click()
    await page.getByLabel('关键词').fill('演示')
    await page.getByRole('button', { name: '搜索', exact: true }).click()
    await page.getByRole('button', { name: '笔记 · 打开记录', exact: true }).click()
    const dialog = page.getByRole('dialog')
    await expect(dialog.getByRole('button', { name: '删除实例', exact: true })).toBeVisible()
    await dialog.getByRole('button', { name: '预览级联删除' }).click()
    await expect(dialog.getByRole('alert')).toContainText('根对象须无上级')
    await dialog.getByRole('button', { name: '重新预览' }).click()
    const list = dialog.getByRole('list', { name: '级联删除范围' })
    await expect(list.getByRole('listitem')).toHaveCount(13)
    await expect(dialog.getByText(/13 个对象、12 条关系，最大深度 1/)).toBeVisible()
    await expect(dialog).not.toContainText(confirmation)
    await expect(dialog).not.toContainText('演示记录')
    const execute = dialog.getByRole('button', { name: '确认级联删除' })
    await expect(execute).toBeDisabled()
    await list.focus()
    await list.press('End')
    await expect(list.getByText('edge-12', { exact: true })).toBeInViewport()
    await list.press('Tab')
    const ack = dialog.getByRole('checkbox')
    await expect(ack).toBeFocused()
    await ack.press('Space')
    await ack.press('Tab')
    await expect(dialog.getByRole('button', { name: '取消删除' })).toBeFocused()
    await page.keyboard.press('Tab')
    await expect(execute).toBeFocused()
    await expect(execute).toBeInViewport()
    expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true)
    expect(calls).toEqual(['/preview', '/preview'])
    await page.keyboard.press('Enter')
    await expect(dialog.getByText(/删除结果尚未确认/)).toBeVisible()
    await expect(execute).toHaveCount(0)
    await dialog.getByRole('button', { name: '查验回执' }).click()
    await expect(dialog.getByText(/暂未找到回执/)).toBeVisible()
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: '查验级联删除回执' }).click()
    await expect(dialog).not.toContainText(confirmation)
    await dialog.getByRole('button', { name: '查验回执' }).click()
    await expect(dialog.getByText(/级联删除已提交，共删除 13 个对象、12 条关系/)).toBeVisible()
    await dialog.getByRole('button', { name: '关闭', exact: true }).click()
    await expect(page.getByRole('button', { name: '查验级联删除回执' })).toHaveCount(0)
    expect(calls).toEqual(['/preview', '/preview', 'execute', '/status', '/status'])
    expect(sameRequest && correctHeaders).toBe(true)
    expect(state.businessRequests).toEqual([])
    expect(state.errors).toEqual([])
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
}
