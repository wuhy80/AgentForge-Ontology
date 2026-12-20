import { test, expect, type Page } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

const capabilities = { backend: 'mysql', maxPageSize: 100, maxSortFields: 1, semanticSearch: true, knowledgeAnswers: true, operations: ['query'] }
const title = { name: '标题', dataType: 'text', searchable: true }
const notes = { schemaId: 'notes', name: '笔记', fields: [{ ...title, id: 'notes-title', semanticSearchable: true }] }
const external = { schemaId: 'external', name: '外部文档', fields: [{ ...title, id: 'external-title', semanticSearchable: false }] }
const legacy = { schemaId: 'legacy', name: '旧目录文档', fields: [{ ...title, id: 'legacy-title' }] }

async function checkKeywordSearch(page: Page, schemaIds: string[]) {
  const searches: unknown[] = []
  await page.route('**/api/data/search', route => {
    searches.push(route.request().postDataJSON())
    return route.fulfill({ json: { data: [], hasMore: false } })
  })
  const keyword = page.getByRole('region', { name: '全文检索', exact: true })
  await keyword.getByLabel('关键词', { exact: true }).fill('车辆保养')
  await keyword.getByRole('button', { name: '搜索', exact: true }).click()
  await expect(keyword.getByRole('region', { name: '检索结果' })).toContainText('没有找到匹配内容')
  expect(searches).toEqual([{ text: '车辆保养', schemaIds, categoryId: 'knowledge', limit: 20 }])
}

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`语义、知识问答与当前引用 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  let rejected = false
  const requests: unknown[] = []
  const hit = { id: 'evidence', schemaId: 'notes', schemaName: '笔记', recordId: 'row', recordEtag: 'etag', fieldId: 'notes-title', fieldName: '标题', chunkIndex: 0, text: '车辆应定期检查轮胎并更换机油。', score: .65 }
  await page.route('**/api/data/capabilities', route => route.fulfill({ json: capabilities }))
  await page.route('**/api/data/query/context*', route => {
    const schemaId = new URL(route.request().url()).searchParams.get('schemaId')
    const models = [notes, external, legacy].filter(model => !schemaId || model.schemaId === schemaId)
    return route.fulfill({ json: { models } })
  })
  await page.route('**/api/data/schemas/notes/instances/row', route => route.fulfill({ json: { id: 'row', schemaId: 'notes', etag: 'current-row', values: { 'notes-title': '重新读取后的当前正文' } } }))
  await page.route('**/api/data/schemas/notes/write-capabilities', route => route.fulfill({ json: { schemaId: 'notes', fields: [{ id: 'notes-title', name: '标题', dataType: 'text' }], operations: [] } }))
  await page.route('**/api/data/semantic-search', route => {
    requests.push(route.request().postDataJSON())
    return route.fulfill({ json: { data: [hit], mode: 'hybrid', hasMore: true } })
  })
  await page.route('**/api/data/knowledge/ask', route => {
    expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
    expect(route.request().postDataJSON()).toEqual(requests[0])
    return rejected ? route.fulfill({ status: 403, json: { code: 'forbidden', message: '当前资料已无权读取' } }) : route.fulfill({ json: { answer: '应定期检查轮胎并更换机油。', citations: [hit], insufficient: false } })
  })
  await page.setViewportSize({ width, height: 1000 })
  await page.goto('/#query', { waitUntil: 'domcontentloaded' })
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('button', { name: '语义与知识问答', exact: true }).click()
  const panel = page.getByRole('region', { name: '语义检索与知识问答', exact: true })
  await expect(panel.getByRole('checkbox', { name: '笔记' })).toBeChecked()
  await expect(panel.getByRole('checkbox')).toHaveCount(1)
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
  const keyword = page.getByRole('region', { name: '全文检索', exact: true })
  await expect(keyword.getByRole('checkbox', { name: '外部文档' })).toBeChecked()
  await expect(keyword.getByRole('checkbox', { name: '旧目录文档' })).toBeChecked()
  await checkKeywordSearch(page, ['notes', 'external', 'legacy'])
  expect(fixture.errors).toEqual([])
})

test('仅有外部映射模型时可翻完目录并切回关键词检索', async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const archive = { schemaId: 'archive', name: '外部档案', fields: [{ ...title, id: 'archive-title', semanticSearchable: false }] }
  await page.route('**/api/data/capabilities', route => route.fulfill({ json: capabilities }))
  await page.route('**/api/data/query/context*', route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor')
    return route.fulfill({ json: cursor === 'more' ? { models: [archive] } : { models: [external], nextCursor: 'more' } })
  })
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/#query', { waitUntil: 'domcontentloaded' })
  await page.getByRole('button', { name: '语义与知识问答', exact: true }).click()
  const panel = page.getByRole('region', { name: '语义检索与知识问答', exact: true })
  await expect(panel.getByRole('status')).toContainText('请加载更多模型')
  await panel.getByRole('button', { name: '加载更多模型' }).click()
  await expect(panel.getByRole('status')).toContainText('外部映射模型的全文字段，请切回关键词检索')
  await expect(panel.getByRole('checkbox')).toHaveCount(0)
  await panel.getByLabel('问题或检索内容').fill('车辆保养')
  await expect(panel.getByRole('button', { name: '检索原文' })).toBeDisabled()
  await expect(panel.getByRole('button', { name: '根据资料回答' })).toBeDisabled()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
  await panel.getByRole('button', { name: '切回关键词检索' }).click()
  const keyword = page.getByRole('region', { name: '全文检索', exact: true })
  await keyword.getByRole('button', { name: '加载更多模型' }).click()
  await keyword.getByRole('checkbox', { name: '外部档案' }).check()
  await checkKeywordSearch(page, ['archive'])
  expect(fixture.errors).toEqual([])
})
