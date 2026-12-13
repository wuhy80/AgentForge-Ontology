import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Definition, Property } from '../src/lib/types'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`质量规则与修正复查 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const schema = fixture.current.find(item => item.definition.id === 'notes')!
  const fields: Property[] = [{ id: 'title', name: '标题', dataType: 'string' }, { id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 3 }]
  const rules = [
    { id: '11111111-1111-4111-8111-111111111111', name: '金额非负', kind: 'assertion' as const, condition: { op: 'gte', field: 'amount', value: '0.000' } },
    { id: '22222222-2222-4222-8222-222222222222', name: '标题重复', kind: 'duplicate' as const, fieldIds: ['title'] },
  ]
  schema.definition.schema!.properties = fields
  schema.definition.schema!.qualityRules = rules
  let saved: Definition | undefined, repaired = false
  const checks: { cursor?: string; ruleIds: string[] }[] = []
  let row = { id: 'row', schemaId: 'notes', etag: 'before', values: { title: '重复标题', amount: '-9007199254740993.001' } }
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { dataQuality: true, schemaMigrations: { addFields: true } } }))
  await page.route('**/api/metadata/definitions/notes/draft', async route => {
    if (route.request().method() !== 'PUT') return route.fallback()
    saved = route.request().postDataJSON()
    return route.fulfill({ json: { ...schema, definition: saved, status: 'draft', hasCurrent: true, etag: 'draft-next' } })
  })
  await page.route('**/api/data/**', async route => {
    const req = route.request(), path = new URL(req.url()).pathname
    const reply = (json: unknown) => route.fulfill({ json })
    if (path === '/api/data/capabilities') return reply({ backend: 'mysql', operations: ['query'], maxPageSize: 100, maxSortFields: 1, dataQuality: true })
    if (path.endsWith('/notes/quality')) return reply({ schemaId: 'notes', fields, rules })
    if (path.endsWith('/notes/quality/check')) {
      expect(req.headers()['x-csrf-token']).toBe('fixture-csrf')
      const body = req.postDataJSON(); checks.push(body)
      return reply({ schemaId: 'notes', fields, rules, checked: body.cursor || repaired ? 1 : 50, data: body.cursor && !repaired ? [{ instance: row, ruleIds: rules.map(rule => rule.id) }] : [], hasMore: !body.cursor && !repaired, ...(!body.cursor && !repaired ? { nextCursor: 'next-batch' } : {}) })
    }
    if (path.endsWith('/notes/write-capabilities')) return reply({ schemaId: 'notes', fields, operations: [{ name: 'update', allowed: true, writeFields: ['*'] }] })
    if (path.endsWith('/notes/instances/row')) {
      if (req.method() === 'PATCH') {
        expect(req.headers()['if-match']).toBe('"before"'); expect(req.headers()['x-csrf-token']).toBe('fixture-csrf')
        expect(req.postDataJSON()).toEqual({ values: { title: '修正标题', amount: '9007199254740993.001' } })
        row = { ...row, etag: 'after', values: req.postDataJSON().values }; repaired = true
      }
      return reply(row)
    }
    return route.fallback()
  })
  await page.setViewportSize({ width, height: 950 }); await page.goto('/#models/notes')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('tab', { name: '数据质量', exact: true }).click()
  await page.getByLabel('质量规则1比较值').fill('0.001')
  await page.getByLabel('质量规则1写入校验').check()
  const panel = page.getByRole('region', { name: '数据质量检查', exact: true })
  await panel.getByRole('button', { name: '开始检查', exact: true }).click()
  await expect(panel.getByText(/仍有记录尚未检查/)).toBeVisible()
  await panel.getByRole('button', { name: '继续检查', exact: true }).click()
  await expect(panel.getByRole('table', { name: '数据质量异常' })).toContainText('-9007199254740993.001')
  expect(checks[1]).toMatchObject({ cursor: 'next-batch', ruleIds: rules.map(rule => rule.id) })
  await panel.getByRole('button', { name: '查看并修正', exact: true }).focus()
  await expect(panel.getByRole('button', { name: '查看并修正', exact: true })).toBeFocused()
  await page.screenshot({ path: `.cache/quality-${width}-${theme}.png`, fullPage: true })
  await page.keyboard.press('Enter')
  const dialog = page.getByRole('dialog', { name: '实例详情' })
  await dialog.getByRole('button', { name: '编辑实例', exact: true }).click()
  await dialog.getByLabel('标题的写入方式').selectOption('value'); await dialog.getByLabel('标题', { exact: true }).fill('修正标题')
  await dialog.getByLabel('金额的写入方式').selectOption('value'); await dialog.getByLabel('金额', { exact: true }).fill('9007199254740993.001')
  await dialog.getByRole('button', { name: '保存修改', exact: true }).click()
  await expect(panel.getByText(/已检查到末尾/)).toBeVisible()
  await expect(panel.getByRole('table', { name: '数据质量异常' })).toHaveCount(0)
  expect(checks.at(-1)?.cursor).toBeUndefined()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await dialog.getByRole('button', { name: '关闭', exact: true }).click()
  await page.getByRole('button', { name: '保存草稿', exact: true }).click()
  await expect.poll(() => saved?.schema?.qualityRules?.[0]).toMatchObject({ condition: { value: '0.001' }, enforce: true })
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
