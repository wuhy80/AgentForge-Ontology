import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Definition } from '../src/lib/types'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`组合归属 ${theme} ${width}px`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  await ontologyFixture(page)
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions', route => {
    if (route.request().method() !== 'POST') return route.fallback()
    saved = route.request().postDataJSON()
    return route.fulfill({ status: 201, json: {
      definition: { ...saved, id: 'new-composition', tenantId: 'ontology-explorer-fixture' }, status: 'draft', etag: 'saved',
    } })
  })
  await page.goto('/#models/new?kind=link')
  await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('textbox', { name: '业务名称', exact: true }).fill('笔记组合')
  await page.getByRole('combobox', { name: '分组', exact: true }).selectOption('content')
  await page.getByRole('combobox', { name: '来源模型', exact: true }).selectOption('notes')
  await page.getByRole('combobox', { name: '目标模型', exact: true }).selectOption('notes')
  await page.getByRole('textbox', { name: '正向业务名称' }).fill('包含段落')
  await page.getByRole('textbox', { name: '反向业务名称' }).fill('所属笔记')
  await page.getByRole('tab', { name: '数据映射' }).click()
  await page.getByRole('combobox', { name: '关系存储方式' }).selectOption('managed')
  const composition = page.getByRole('checkbox', { name: /组合归属/ })
  await composition.scrollIntoViewIfNeeded()
  await composition.focus()
  await expect(composition).toBeFocused()
  await composition.press('Space')
  await expect(composition).toBeChecked()
  await expect(page.getByLabel('记录关系有效时间')).toBeDisabled()
  await expect(page.getByLabel('按来源对象维护成员顺序')).toBeDisabled()
  await expect(page.getByLabel('关系拓扑')).toBeDisabled()
  await expect(page.getByText(/所有组合关系共同检查循环/)).toBeVisible()
  await page.getByRole('tab', { name: '业务定义' }).click()
  for (const name of ['多对一', '多对多']) await expect(page.getByRole('option', { name })).toBeDisabled()
  await page.getByRole('tab', { name: '数据映射' }).click()
  await expect(composition).toBeChecked()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  const save = page.getByRole('button', { name: '保存草稿' })
  await save.scrollIntoViewIfNeeded()
  await expect(save).toBeInViewport()
  await save.click()
  await expect.poll(() => saved?.link).toMatchObject({ composition: true, sourceSchemaId: 'notes', targetSchemaId: 'notes',
    cardinality: '1:N', storageBinding: { mode: 'managed' } })
})
