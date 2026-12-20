import { test, expect, type Page } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

async function setup(page: Page, width: number) {
  await page.setViewportSize({ width, height: 844 })
  const state = await ontologyFixture(page)
  const fields = state.current.find(item => item.definition.id === 'notes')!.definition.schema!.properties
  const root = '/api/data/schemas/notes/instances/root'
  await page.route('**/api/data/**', async route => {
    const req = route.request(), path = new URL(req.url()).pathname
    const reply = (json: unknown) => route.fulfill({ json })
    if (path === '/api/data/query/context') return reply({ models: [{ schemaId: 'notes', name: '笔记',
      fields: fields.map(field => ({ ...field, searchable: true })) }] })
    if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
    if (path === '/api/data/search') return reply({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'root',
      fields: [{ fieldId: 'notes-title', name: '标题', fragments: [{ text: '演示', match: true }] }] }], hasMore: false })
    if (path === '/api/data/schemas/notes/write-capabilities') return reply({ schemaId: 'notes',
      operations: ['update', 'delete'].map(name => ({ name, allowed: true, writeFields: ['*'] })), fields })
    if (path === root && req.method() === 'GET') return reply({ id: 'root', schemaId: 'notes', etag: 'before', values: { 'notes-title': '演示记录' } })
    return route.fallback()
  })
  return { state, root }
}

async function openRoot(page: Page, theme: string) {
  await page.goto('/#query')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('button', { name: '全文检索', exact: true }).click()
  await page.getByLabel('关键词').fill('演示')
  await page.getByRole('button', { name: '搜索', exact: true }).click()
  await page.getByRole('button', { name: '笔记 · 打开记录', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByRole('button', { name: '删除实例', exact: true })).toBeVisible()
  await dialog.getByRole('button', { name: '预览级联删除' }).click()
  return dialog
}

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) {
  test(`实例级联删除预览、确认和回执 ${theme} ${width}px`, async ({ page }) => {
    const { state, root } = await setup(page, width)
    const calls: string[] = []
    let checked = 0, rejected = false, sameRequest = true, correctHeaders = true
    const confirmation = 'mock-confirmation-only'
    let key: string | undefined
    await page.route(new RegExp(root + '/cascade-delete'), async route => {
      const req = route.request(), path = new URL(req.url()).pathname
      const reply = (json: unknown, status = 200) => route.fulfill({ json, status })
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
    const dialog = await openRoot(page, theme)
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

  for (const recovery of ['查验', '刷新']) test(`分批删除中断后${recovery}并重开根对象 ${theme} ${width}px`, async ({ page }) => {
    const { state, root } = await setup(page, width)
    const calls: string[] = []
    const confirmation = 'mock-batch-only'
    let original = '', correct = true
    await page.route(new RegExp(root + '/cascade-delete'), async route => {
      const req = route.request()
      const step = new URL(req.url()).pathname.slice((root + '/cascade-delete').length)
      calls.push(step)
      correct &&= req.method() === 'POST' && req.headers()['if-match'] === '"before"' && req.headers()['x-csrf-token'] === 'fixture-csrf'
      const body = req.postDataJSON()
      if (step === '/preview' || step === '/batch/preview') {
        correct &&= Object.keys(body).length === 0
        if (step === '/preview' && !original) return route.fulfill({ status: 422, json: { error: { code: 'cascade_budget', message: '超限' } } })
        const objectCount = original ? 50 : 100
        return route.fulfill({ json: {
          ...(original ? { confirmation: 'new-atomic-only' } : { confirmation, batchObjectCount: 50, batchLinkCount: 50 }),
          expiresAt: new Date(Date.now() + 300000).toISOString(), objectCount, linkCount: objectCount - 1, maxDepth: 1,
          objects: [{ schemaId: 'notes', id: 'root', depth: 0 }, ...Array.from({ length: objectCount - 1 }, (_, i) => ({
            schemaId: 'parts', id: 'part-' + (i + 1), parentSchemaId: 'notes', parentId: 'root',
            linkId: 'contains', edgeId: 'edge-' + (i + 1), depth: 1,
          }))],
        } })
      }
      if (step === '/batch') {
        correct &&= !original && Object.keys(body).length === 2 && body.confirmation === confirmation && !!body.idempotencyKey
        original = req.postData()!
        return route.fulfill({ status: 503, json: { error: { code: 'unknown', message: '响应中断' } } })
      }
      correct &&= step === '/batch/status' && req.postData() === original
      return route.fulfill({ json: { status: 'committed', committed: true, replayed: true, objectCount: 50, linkCount: 50, remainingObjectCount: 50 } })
    })
    const dialog = await openRoot(page, theme)
    await expect(dialog.getByRole('alert')).toContainText('51 至 100')
    expect(calls).toEqual(['/preview'])
    await dialog.getByRole('button', { name: '预览分批删除' }).click()
    const list = dialog.getByRole('list', { name: '级联删除范围' })
    const rows = list.getByRole('listitem')
    await expect(rows).toHaveCount(100)
    await expect(dialog).toContainText('保留前 50 个对象（含根）及 49 条关系')
    await expect(dialog).toContainText('本批删除 50 个对象、50 条关系')
    await expect(dialog).not.toContainText(confirmation)
    await expect(rows.nth(49)).toContainText('保留 · #50')
    await expect(rows.nth(50)).toContainText('本批删除 · #51')
    const execute = dialog.getByRole('button', { name: '确认删除本批' })
    await expect(execute).toBeDisabled()
    await dialog.getByRole('button', { name: '定位本批首项' }).press('Enter')
    await expect(rows.nth(50)).toBeFocused()
    await expect(list.getByText('edge-50', { exact: true })).toBeInViewport()
    await list.press('End')
    await expect(list.getByText('edge-99', { exact: true })).toBeInViewport()
    await list.press('Tab')
    const ack = dialog.getByRole('checkbox', { name: /保留根对象/ })
    await expect(ack).toBeFocused()
    await ack.press('Space')
    await ack.press('Tab')
    await expect(dialog.getByRole('button', { name: '取消删除' })).toBeFocused()
    await page.keyboard.press('Tab')
    await expect(execute).toBeFocused()
    await expect(execute).toBeInViewport()
    expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true)
    expect(calls).toEqual(['/preview', '/batch/preview'])
    await page.keyboard.press('Enter')
    await expect(dialog).toContainText('删除结果尚未确认')
    await expect(dialog).toContainText('刷新或中断后')
    await expect(execute).toHaveCount(0)
    expect(await page.evaluate(token => JSON.stringify([localStorage, sessionStorage]).includes(token), confirmation)).toBe(false)
    const pending = page.getByRole('button', { name: '查验分批删除回执' })
    await page.keyboard.press('Escape')
    await expect(pending).toBeVisible()
    const expected = ['/preview', '/batch/preview', '/batch']
    if (recovery === '查验') {
      await pending.click()
      await dialog.getByRole('button', { name: '查验回执' }).click()
      await expect(dialog).toContainText('分批删除已提交')
      await expect(dialog).toContainText('重新打开根对象')
      await expect(dialog).not.toContainText('实例已删除')
      await dialog.getByRole('button', { name: '关闭', exact: true }).click()
      expected.push('/batch/status')
    }
    expect(calls).toEqual(expected)
    await page.reload()
    await openRoot(page, theme)
    await expect(pending).toHaveCount(0)
    await expect(rows).toHaveCount(50)
    await expect(dialog.getByRole('checkbox', { name: /同时删除根对象/ })).not.toBeChecked()
    await expect(dialog.getByRole('button', { name: '确认级联删除' })).toBeDisabled()
    expect(calls).toEqual([...expected, '/preview'])
    expect(correct).toBe(true)
    expect(state.businessRequests).toEqual([])
    expect(state.errors).toEqual([])
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
}
