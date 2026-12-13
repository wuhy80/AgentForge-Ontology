import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Definition } from '../src/lib/types'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`条件平均值汇总 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const root = fixture.current.find(item => item.definition.id === 'tags')!
  const neighbor = fixture.current.find(item => item.definition.id === 'notes')!
  neighbor.definition.schema!.properties.push({ id: 'amount', name: '金额', dataType: 'decimal', precision: 21, scale: 3 })
  neighbor.definition.schema!.properties.find(field => field.id === 'notes-status')!.enumValues = [{ code: 'old', label: '历史', deprecated: true }]
  let saved: Definition | undefined
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { schemaMigrations: { addFields: true, relationCalculation: true } } }))
  await page.route('**/api/metadata/schemas/tags/links', route => route.fulfill({ json: { data: [{ linkRef: { id: 'note-tags' }, name: '标记笔记', direction: 'in', sourceSchemaId: 'tags', targetSchemaId: 'notes', cardinality: 'N:M', hasStorageBinding: true, storageMode: 'managed' }] } }))
  await page.route('**/api/metadata/definitions/tags/draft', async route => {
    if (route.request().method() !== 'PUT') return route.fallback()
    saved = route.request().postDataJSON()
    return route.fulfill({ json: { ...root, definition: saved, status: 'draft', hasCurrent: true } })
  })
  await page.setViewportSize({ width, height: 900 }); await page.goto('/#models/tags')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('tab', { name: '属性配置' }).click()
  await page.getByRole('button', { name: '添加属性', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '添加属性', exact: true })
  const apply = dialog.getByRole('button', { name: '添加属性', exact: true })
  await dialog.getByLabel('对象属性第2项名称').fill('平均金额')
  await dialog.getByLabel('虚拟计算', { exact: true }).check()
  await dialog.getByRole('combobox', { name: '计算方式', exact: true }).selectOption('relation')
  await dialog.getByRole('combobox', { name: '汇总关系', exact: true }).selectOption('note-tags:in')
  await dialog.getByRole('combobox', { name: '汇总运算', exact: true }).selectOption('avg')
  await dialog.getByRole('combobox', { name: '对端数值属性', exact: true }).selectOption('amount')
  await dialog.getByLabel('筛选对端记录', { exact: true }).check()
  await dialog.getByLabel('汇总字段', { exact: true }).selectOption('amount')
  await dialog.getByLabel('汇总比较值', { exact: true }).fill('1.0001')
  await expect(dialog.getByRole('alert')).toContainText('精度')
  await expect(apply).toBeDisabled()
  await dialog.getByLabel('汇总条件类型', { exact: true }).selectOption('and')
  await dialog.getByLabel('汇总字段', { exact: true }).selectOption('amount')
  await dialog.getByLabel('汇总运算符', { exact: true }).selectOption('gt')
  await dialog.getByLabel('汇总比较值', { exact: true }).fill('9007199254740993.001')
  await dialog.getByRole('button', { name: '添加子条件', exact: true }).click()
  await dialog.getByLabel('汇总字段', { exact: true }).nth(1).selectOption('notes-status')
  await dialog.getByLabel('汇总比较值', { exact: true }).nth(1).selectOption('old')
  await expect(apply).toBeEnabled()
  await dialog.getByLabel('汇总比较值', { exact: true }).nth(1).focus()
  await page.keyboard.press('Tab')
  await expect(dialog.getByRole('button', { name: '移除此子条件', exact: true }).nth(1)).toBeFocused()
  await expect(dialog.getByText(/其他运算忽略空值/)).toBeVisible()
  await dialog.screenshot({ path: `.cache/relation-calculation-${width}-${theme}.png` })
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await apply.click()
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect.poll(() => saved?.schema?.properties.at(-1)?.calculation?.expression).toEqual({ op: 'avg', args: [], relation: { linkId: 'note-tags', direction: 'in', neighborSchemaId: 'notes', fieldId: 'amount', where: { op: 'and', args: [{ op: 'gt', field: 'amount', value: '9007199254740993.001' }, { op: 'eq', field: 'notes-status', value: 'old' }] } } })
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
