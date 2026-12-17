import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Property } from '../src/lib/types'

for (const temporal of [false, true]) for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`文件预览和${temporal ? '时态' : '普通'}关联匹配 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const model = fixture.current.find(item => item.definition.id === 'notes')!
  const fields: Property[] = [{ id: 'title', name: '标题', dataType: 'string', required: true }, { id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 3, nullable: true }]
  model.definition.schema!.properties = fields
  const previews: string[] = [], submissions: Record<string, unknown>[] = []
  const submissionKeys: string[] = []
  let matches = 0
  const customerLink = { linkRef: { id: 'customers' }, name: '所属客户', direction: 'out', targetSchemaId: 'tags', sourceSchemaId: 'notes', cardinality: 'N:M', storageMode: 'managed', hasStorageBinding: true, hasProperties: false, temporal }
  await page.route('**/api/metadata/schemas/notes/links', route => route.fulfill({ json: { data: [
    customerLink,
    { ...customerLink, linkRef: { id: 'with-properties' }, name: '带属性的关系', hasProperties: true },
    { ...customerLink, linkRef: { id: 'unbound' }, name: '仅定义的关系', hasStorageBinding: false },
  ] } }))
  await page.route('**/api/data/**', async route => {
    const req = route.request(), url = new URL(req.url()), path = url.pathname
    const reply = (json: unknown) => route.fulfill({ json })
    if (path === '/api/data/capabilities') return reply({ backend: 'mysql', operations: ['query'], links: true, maxSortFields: 1, maxPageSize: 100, importPreview: ['csv', 'xlsx'], importMatches: true, csvImportLinks: true, csvImportTemporalLinks: temporal })
    if (path.endsWith('/notes/write-capabilities')) return reply({ schemaId: 'notes', fields, operations: [{ name: 'create', allowed: true, writeFields: ['*'] }] })
    if (path === '/api/data/query/context') return reply({ models: [{ schemaId: url.searchParams.get('schemaId') ?? 'notes', name: '笔记', fields: url.searchParams.get('schemaId') === 'tags' ? [{ id: 'code', name: '客户编码', dataType: 'string' }] : fields }], hasMore: false })
    if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
    if (path === '/api/data/csv-imports') {
      if (req.method() === 'POST') { submissions.push(req.postDataJSON()); submissionKeys.push(req.headers()['idempotency-key']); expect(req.headers()['x-csrf-token']).toBe('fixture-csrf'); expect(req.headers()['idempotency-key']).toBeTruthy(); return submissions.length === 1 ? route.abort('failed') : reply({ id: 'job', status: 'queued' }) }
      return reply([])
    }
    if (path.endsWith('/import-preview')) {
      previews.push(url.search)
      expect(req.headers()['if-match']).toBe('"notes-current"')
      expect(req.headers()['x-csrf-token']).toBe('fixture-csrf')
      expect(req.postDataBuffer()?.length).toBeGreaterThan(0)
      return reply({ schemaId: 'notes', schemaEtag: 'notes-current', sheetNames: ['订单', '归档'], sheetName: url.searchParams.get('sheet') || '订单', headers: ['外部标题', '金额', '客户', ...(temporal ? ['合同开始', '合同结束'] : [])], fields,
        rows: [{ rowNumber: 2, cells: ['账单A', '9007199254740993.001', '重复客户', ...(temporal ? ['', '2026-12-17T00:00:00.000002Z'] : [])] }], issues: [] })
    }
    if (path.endsWith('/tags/import-match')) { matches++; return reply({ schemaId: 'tags', fieldId: 'code', matches: [{ index: 0, ...(req.postDataJSON().values[0] === 'C-001' ? { status: 'matched', id: 'customer-id' } : { status: 'ambiguous' }) }] }) }
    return route.fallback()
  })
  await page.setViewportSize({ width, height: 950 }); await page.goto('/#query')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByRole('button', { name: 'CSV 导入任务', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '文件导入任务', exact: true })
  await dialog.getByLabel('CSV 或 Excel 文件', { exact: true }).setInputFiles({ name: '账单.xlsx', mimeType: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet', buffer: Buffer.from('synthetic workbook fixture') })
  await dialog.getByRole('combobox', { name: '工作表', exact: true }).selectOption('归档')
  await expect(dialog.getByRole('table', { name: '文件1 原始数据' })).toContainText('原始行')
  await dialog.getByLabel('文件1 第1列用途').selectOption('title')
  await dialog.getByLabel('文件1 第3列用途').selectOption('link:customers:out')
  await expect(dialog.getByRole('option', { name: /带属性的关系|仅定义的关系/ })).toHaveCount(0)
  await dialog.getByLabel('文件1 第3列匹配字段').selectOption('code')
  if (temporal) {
    const start = dialog.getByLabel('文件1 第4列用途')
    await start.focus()
    await expect(start).toBeFocused()
    await start.selectOption('validFrom:2')
    await dialog.getByLabel('文件1 第5列用途').selectOption('validTo:2')
    await dialog.getByRole('button', { name: '核对字段与关联', exact: true }).click()
    await expect(dialog.getByText('第 2 行，第 4 列：请填写关联生效时间')).toBeVisible()
    expect(matches).toBe(0)
    await dialog.getByLabel('文件1 第2行第4列').fill('2026-12-17T08:00:00.000001+08:00')
  }
  await dialog.getByRole('button', { name: '核对字段与关联', exact: true }).click()
  await expect(dialog.getByText(/匹配到多个/)).toBeVisible()
  await expect(dialog.getByRole('button', { name: '开始导入', exact: true })).toBeDisabled()
  await dialog.getByLabel('文件1 第2行第3列').fill('C-001')
  await dialog.getByRole('button', { name: '核对字段与关联', exact: true }).click()
  await expect(dialog.getByText(/字段与关联已核对/)).toBeVisible()
  await expect(dialog.getByRole('table', { name: '文件1 关联核对' })).toContainText('customer-id')
  if (temporal) await expect(dialog.getByRole('table', { name: '文件1 关联核对' })).toContainText('2026-12-17T00:00:00.000001Z')
  expect(await dialog.evaluate(element => element.scrollWidth <= element.clientWidth + 1)).toBe(true)
  if (width === 390) {
    const table = dialog.getByRole('table', { name: '文件1 原始数据' })
    expect(await table.evaluate(element => {
      const wrapper = element.parentElement!
      wrapper.scrollLeft = wrapper.scrollWidth
      const scrolled = wrapper.scrollLeft > 0
      wrapper.scrollLeft = 0
      return scrolled
    })).toBe(true)
  }
  await dialog.getByRole('button', { name: '开始导入', exact: true }).focus()
  await expect(dialog.getByRole('button', { name: '开始导入', exact: true })).toBeFocused()
  await dialog.screenshot({ path: `.cache/import-${temporal ? 'temporal-' : ''}${width}-${theme}.png` })
  await page.keyboard.press('Enter')
  await expect.poll(() => submissions.length).toBe(1)
  await expect(dialog.getByRole('button', { name: '重试原提交', exact: true })).toBeEnabled()
  await expect(dialog.getByRole('button', { name: '关闭对话框' })).toBeDisabled()
  await expect(dialog.getByLabel('文件1 第2行第3列')).toBeDisabled()
  await dialog.getByRole('button', { name: '重试原提交', exact: true }).click()
  await expect.poll(() => submissions.length).toBe(2)
  expect(submissions[1]).toEqual(submissions[0]); expect(submissionKeys[1]).toBe(submissionKeys[0]); expect(matches).toBe(2)
  expect(submissions[0]).toMatchObject({ chunks: [[{ values: { title: '账单A', amount: '9007199254740993.001' } }]], links: [[{ linkId: 'customers', source: { clientKey: '文件1-row-2' }, target: { id: 'customer-id' } }]] })
  if (temporal) expect(submissions[0]).toMatchObject({ links: [[{ validFrom: '2026-12-17T00:00:00.000001Z', validTo: '2026-12-17T00:00:00.000002Z' }]] })
  expect(previews).toHaveLength(2)
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
