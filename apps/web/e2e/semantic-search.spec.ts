import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`语义、知识问答与当前引用 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  let rejected = false
  const requests: unknown[] = []
  const hit = { id: 'evidence', schemaId: 'notes', schemaName: '笔记', recordId: 'row', recordEtag: 'etag', fieldId: 'notes-title', fieldName: '标题', chunkIndex: 0, text: '车辆应定期检查轮胎并更换机油。', score: .65 }
  await page.route('**/api/data/capabilities', route => route.fulfill({ json: { backend: 'mysql', maxPageSize: 100, maxSortFields: 1, semanticSearch: true, knowledgeAnswers: true, operations: ['query'] } }))
  await page.route('**/api/data/query/context*', route => route.fulfill({ json: { models: [{ schemaId: 'notes', name: '笔记', fields: [{ id: 'notes-title', name: '标题', dataType: 'text', searchable: true }] }] } }))
  await page.route('**/api/data/schemas/notes/instances/row', route => route.fulfill({ json: { id: 'row', schemaId: 'notes', etag: 'current-row', values: { 'notes-title': '重新读取后的当前正文' } } }))
  await page.route('**/api/data/schemas/notes/write-capabilities', route => route.fulfill({ json: { schemaId: 'notes', fields: [{ id: 'notes-title', name: '标题', dataType: 'text' }], operations: [] } }))
  await page.route('**/api/data/semantic-search', route => {
    requests.push(route.request().postDataJSON())
    return route.fulfill({ json: { data: [hit], mode: 'hybrid', hasMore: true } })
  })
  await page.route('**/api/data/knowledge/ask', route => {
    expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
    return rejected ? route.fulfill({ status: 403, json: { code: 'forbidden', message: '当前资料已无权读取' } }) : route.fulfill({ json: { answer: '应定期检查轮胎并更换机油。', citations: [hit], insufficient: false } })
  })
  await page.setViewportSize({ width, height: 1000 })
  await page.goto('/#query', { waitUntil: 'domcontentloaded' })
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('button', { name: '语义与知识问答', exact: true }).click()
  const panel = page.getByRole('region', { name: '语义检索与知识问答', exact: true })
  await panel.getByLabel('问题或检索内容').fill('怎样维护我的轿车？')
  await panel.getByRole('button', { name: '检索原文', exact: true }).click()
  await expect(panel.getByRole('region', { name: '语义检索结果' })).toContainText('车辆应定期检查轮胎')
  expect(requests).toEqual([{ text: '怎样维护我的轿车？', schemaIds: ['notes'], categoryId: 'knowledge', mode: 'hybrid', limit: 20 }])
  await panel.getByRole('button', { name: '根据资料回答', exact: true }).focus()
  await page.keyboard.press('Enter')
  await expect(panel.getByRole('region', { name: '知识问答结果' })).toContainText('笔记 · 标题')
  await expect(panel.getByRole('button', { name: '打开当前来源记录' })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
  await panel.screenshot({ path: `.cache/semantic-${width}-${theme}.png` })
  const readsBefore = fixture.definitionReads.length
  await panel.getByRole('button', { name: '打开当前来源记录' }).click()
  const detail = page.getByRole('dialog', { name: '实例详情' })
  await expect(detail).toContainText('重新读取后的当前正文')
  await page.keyboard.press('Escape')
  expect(fixture.definitionReads.length).toBe(readsBefore)
  rejected = true
  await panel.getByRole('button', { name: '根据资料回答', exact: true }).click()
  await expect(panel.getByRole('alert')).toContainText('无权读取')
  await expect(panel.getByRole('region', { name: '知识问答结果' })).toHaveCount(0)
  await panel.getByRole('button', { name: '切回关键词检索' }).click()
  await expect(page.getByRole('region', { name: '全文检索', exact: true })).toBeVisible()
  expect(fixture.errors).toEqual([])
})
