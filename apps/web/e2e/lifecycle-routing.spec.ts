import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Definition } from '../src/lib/types'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`条件分支配置 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const record = fixture.current.find(item => item.definition.id === 'tags')!
  record.definition.schema!.properties.push({ id: 'amount', name: '金额', dataType: 'decimal', precision: 21, scale: 3 })
  const ids = Array.from({ length: 6 }, () => crypto.randomUUID())
  record.definition.schema!.lifecycle = { initialStageId: ids[0], stages: [{ id: ids[0], name: '草稿' }, { id: ids[1], name: '金额判断' }, { id: ids[2], name: '完成' }], transitions: [{ id: ids[3], name: '提交', from: ids[0], to: ids[1] }, { id: ids[4], name: '高额', from: ids[1], to: ids[2] }, { id: ids[5], name: '普通', from: ids[1], to: ids[0] }] }
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions/tags/draft', async route => {
    if (route.request().method() !== 'PUT') return route.fallback()
    saved = route.request().postDataJSON()
    return route.fulfill({ json: { ...record, definition: saved, status: 'draft', hasCurrent: true } })
  })
  await page.setViewportSize({ width, height: 900 }); await page.goto('/#models/tags')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('tab', { name: '记录流程' }).click()
  const panel = page.getByText('阶段2条件分支', { exact: true }).locator('..')
  await panel.locator('summary').click()
  await panel.getByRole('button', { name: '配置条件分支', exact: true }).click()
  await panel.getByLabel('分支字段', { exact: true }).selectOption('amount')
  await panel.getByLabel('分支运算符', { exact: true }).selectOption('gt')
  await panel.getByLabel('分支比较值', { exact: true }).fill('9007199254740993.001')
  await panel.getByLabel('分支1流转', { exact: true }).selectOption(ids[4])
  await panel.getByLabel('默认分支流转', { exact: true }).selectOption(ids[5])
  await panel.getByLabel('默认分支流转', { exact: true }).focus()
  await expect(panel.getByLabel('默认分支流转', { exact: true })).toBeFocused()
  await page.keyboard.press('Tab')
  await expect(panel.getByRole('button', { name: '关闭条件分支', exact: true })).toBeFocused()
  await panel.screenshot({ path: `.cache/routing-form-${width}-${theme}.png` })
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect.poll(() => saved?.schema?.lifecycle?.stages[1].routing?.branches[0].when.value).toBe('9007199254740993.001')
  expect(saved?.schema?.lifecycle?.stages[1].routing?.defaultTransitionId).toBe(ids[5])
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})

for (const width of [1440, 390]) test(`自动分支历史 ${width}px`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const model = fixture.current.find(item => item.definition.id === 'notes')!
  model.definition.schema!.lifecycle = { initialStageId: 'draft', stages: [{ id: 'draft', name: '草稿' }, { id: 'route', name: '判断' }, { id: 'done', name: '完成' }] }
  await page.route('**/api/data/**', async route => {
    const path = new URL(route.request().url()).pathname, reply = (json: unknown) => route.fulfill({ json })
    if (path.endsWith('/query/context')) return reply({ models: [{ schemaId: 'notes', name: '笔记', fields: [{ id: 'notes-title', name: '标题', dataType: 'text', searchable: true }] }] })
    if (path.endsWith('/saved-queries')) return reply({ data: [], hasMore: false })
    if (path.endsWith('/search')) return reply({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'row', fields: [{ fieldId: 'notes-title', name: '标题', fragments: [{ text: '分支历史', match: true }] }] }], hasMore: false })
    if (path.endsWith('/write-capabilities')) return reply({ operations: [] })
    if (path.endsWith('/instances/row')) return reply({ id: 'row', schemaId: 'notes', etag: 'v1', values: { 'notes-title': '分支历史' } })
    if (path.endsWith('/row/lifecycle')) return reply({ stages: model.definition.schema!.lifecycle!.stages, stageId: 'done', transitions: [], history: [{ id: 'auto', from: 'route', to: 'done', name: '符合条件', automatic: true, at: '2026-12-13T00:00:00Z' }] })
    return route.fallback()
  })
  await page.setViewportSize({ width, height: 900 }); await page.goto('/#query')
  await page.getByRole('button', { name: '全文检索', exact: true }).click()
  await page.getByLabel('关键词').fill('分支'); await page.getByRole('button', { name: '搜索', exact: true }).click()
  await page.getByRole('button', { name: '笔记 · 打开记录', exact: true }).click()
  await expect(page.getByText('自动条件分支', { exact: true })).toBeVisible()
  await expect(page.getByText('符合条件 · 判断 → 完成', { exact: true })).toBeVisible()
})
