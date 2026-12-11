import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Definition } from '../src/lib/types'

for (const width of [1440, 390]) test(`托管关系拓扑在 ${width}px 可配置并保存`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  await ontologyFixture(page)
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions', (route) => {
    if (route.request().method() !== 'POST') return route.fallback()
    saved = route.request().postDataJSON()
    return route.fulfill({ status: 201, json: {
      definition: { ...saved, id: 'new-topology', tenantId: 'ontology-explorer-fixture' }, status: 'draft', etag: 'saved',
    } })
  })
  await page.goto('/#models/new?kind=link')
  await page.getByRole('textbox', { name: '业务名称', exact: true }).fill('笔记层级')
  await page.getByRole('combobox', { name: '分组', exact: true }).selectOption('content')
  await page.getByRole('combobox', { name: '来源模型', exact: true }).selectOption('notes')
  await page.getByRole('combobox', { name: '目标模型', exact: true }).selectOption('notes')
  await page.getByRole('textbox', { name: '正向业务名称', exact: true }).fill('子笔记')
  await page.getByRole('textbox', { name: '反向业务名称', exact: true }).fill('父笔记')
  await page.getByRole('tab', { name: '数据映射', exact: true }).click()
  const topology = page.getByRole('combobox', { name: '关系拓扑', exact: true })
  await expect(topology).toBeDisabled()
  await page.getByRole('combobox', { name: '关系存储方式', exact: true }).selectOption('managed')
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await topology.focus()
    await expect(topology).toBeFocused()
    await topology.selectOption(theme === '精密白' ? 'dag' : 'tree')
    const scope = page.getByRole('combobox', { name: '业务上下文模型' })
    await scope.selectOption('notes')
    await scope.focus()
    await expect(scope).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  }
  await page.getByRole('button', { name: '保存草稿' }).click()
  await expect.poll(() => saved?.link).toMatchObject({ sourceSchemaId: 'notes', targetSchemaId: 'notes',
    topology: 'tree', contextSchemaId: 'notes', cardinality: '1:N', storageBinding: { mode: 'managed' } })
})
