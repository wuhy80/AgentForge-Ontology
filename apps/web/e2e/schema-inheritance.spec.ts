import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { DefinitionRecord, QuerySpec } from '../src/lib/types'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`模型继承与具体类型记录 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const root = fixture.current.find(item => item.definition.id === 'notes')!
  root.definition.schema!.abstract = true
  root.definition.schema!.droppedFieldIds = ['legacy-notes-field']
  root.definition.schema!.properties = [{ id: 'notes-title', name: '标题', dataType: 'string', required: true }]
  root.definition.schema!.indexes = [{ id: 'notes-title-index', name: '标题索引', fieldIds: ['notes-title'], unique: false }]
  const child = (id: string, name: string): DefinitionRecord => ({ ...structuredClone(root), etag: `${id}-current`, definition: { ...structuredClone(root.definition), id, name,
    schema: { ...structuredClone(root.definition.schema!), droppedFieldIds: undefined, inheritedDroppedFields: [{ fieldId: 'legacy-notes-field', inheritedFrom: 'notes' }], abstract: false, baseSchemaRef: { id: 'notes' }, ancestorIds: ['notes'], properties: [
      { ...root.definition.schema!.properties[0], inheritedFrom: 'notes' }, { id: `${id}-power`, name: '功率', dataType: 'decimal', precision: 18, scale: 3, nullable: true },
    ], indexes: root.definition.schema!.indexes!.map(index => ({ ...index, inheritedFrom: 'notes' })) } } })
  fixture.current.push(child('motor', '电机'), child('pump', '水泵'))
  const queries: QuerySpec[] = [], paths: string[] = [], methods: string[] = [], patches: unknown[] = []
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { definitions: ['schema', 'enum', 'link', 'action', 'function'], lifecycle: ['draft', 'active'], schemaModes: ['schema_2_db'], storageLayouts: ['single'], schemaInheritance: true } }))
  await page.route('**/api/data/**', async route => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname
    const reply = (json: unknown) => route.fulfill({ json })
    if (path === '/api/data/capabilities') return reply({ backend: 'mysql', operations: ['query'], schemaInheritance: true, subtypeQueries: true, maxPageSize: 100 })
    if (path === '/api/data/query/context') return reply({ models: [], hasMore: false })
    if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
    if (path.endsWith('/write-capabilities')) {
      const schemaId = path.split('/')[4]
      return reply({ schemaId, operations: schemaId === 'notes' ? [] : [{ name: 'update', allowed: true, writeFields: ['*'] }, { name: 'delete', allowed: true, writeFields: [] }] })
    }
    if (path === '/api/data/query') {
      const query = request.postDataJSON() as QuerySpec; queries.push(query)
      return reply({ fields: root.definition.schema!.properties, data: query.includeSubtypes ? ['motor', 'pump'].map(schemaId => ({ id: 'same-id', schemaId, etag: `${schemaId}-row`, values: { 'notes-title': schemaId === 'motor' ? '电机记录' : '水泵记录' } })) : [], hasMore: false })
    }
    if (path.endsWith('/instances/same-id')) {
      paths.push(path)
      methods.push(request.method())
      const schemaId = path.split('/')[4]
      if (request.method() === 'PATCH') { patches.push(request.postDataJSON()); expect(request.headers()['x-csrf-token']).toBe('fixture-csrf'); expect(request.headers()['if-match']).toBe('"pump-row"') }
      return reply({ id: 'same-id', schemaId, etag: `${schemaId}-row`, values: { 'notes-title': request.method() === 'PATCH' ? '水泵记录更新' : '水泵记录', [`${schemaId}-power`]: '900719925474.001' } })
    }
    return route.fallback()
  })
  await page.setViewportSize({ width, height: 950 }); await page.goto('/#models/motor')
  await page.getByRole('button', { name: theme, exact: true }).click()
  const editor = page.getByRole('region', { name: '模型编辑', exact: true })
  await expect(editor.getByRole('table', { name: '对象属性列表' })).toContainText('继承自 笔记')
  await expect(editor.getByRole('button', { name: '编辑对象属性第1项' })).toHaveCount(0)
  await editor.getByRole('tab', { name: /索引信息/ }).click()
  await expect(editor.getByRole('textbox', { name: '索引1名称', exact: true })).toBeDisabled()
  await expect(editor.getByRole('combobox', { name: '索引1类型', exact: true })).toBeDisabled()
  await expect(editor.getByRole('combobox', { name: '索引1第一个属性', exact: true })).toBeDisabled()
  await expect(editor.getByRole('combobox', { name: '索引1第二个属性', exact: true })).toBeDisabled()
  await expect(editor.getByRole('button', { name: '删除索引1', exact: true })).toHaveCount(0)
  await editor.getByRole('tab', { name: '基础信息', exact: true }).click()
  await expect(editor.getByRole('combobox', { name: '父模型', exact: true })).toHaveValue('notes')
  await expect(editor.getByRole('combobox', { name: '父模型', exact: true })).toBeDisabled()
  await expect(editor.getByRole('checkbox', { name: /抽象模型/ })).toBeDisabled()
  const inheritanceSummary = editor.getByText('核对继承属性与来源', { exact: true })
  await inheritanceSummary.click()
  await inheritanceSummary.focus()
  await expect(inheritanceSummary).toBeFocused()
  await expect(page.getByRole('link', { name: '跳转到主要内容', exact: true })).not.toBeFocused()
  const skipLink = await page.getByRole('link', { name: '跳转到主要内容', exact: true }).boundingBox()
  expect(skipLink && skipLink.y + skipLink.height).toBeLessThanOrEqual(0)
  await page.screenshot({ path: `.cache/inheritance-model-${width}-${theme}.png` })
  const deletedFields = editor.getByText('查看继承的永久删除标记', { exact: true })
  await deletedFields.click(); await deletedFields.focus(); await expect(deletedFields).toBeFocused()
  const markerTable = editor.getByRole('table', { name: '继承的永久删除标记' })
  await expect(markerTable).toContainText('legacy-notes-field'); await expect(markerTable).toContainText('笔记')
  await expect(markerTable.getByRole('button')).toHaveCount(0); await expect(markerTable.getByRole('textbox')).toHaveCount(0)
  await page.screenshot({ path: `.cache/inheritance-markers-${width}-${theme}.png` })
  await page.goto('/#query'); await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByRole('checkbox', { name: '标题', exact: true }).check()
  await page.getByRole('checkbox', { name: '包含子类型', exact: true }).check()
  await expect(page.getByRole('button', { name: '新建实例', exact: true })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'CSV 导入任务', exact: true })).toHaveCount(0)
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  const results = page.getByRole('region', { name: '查询结果', exact: true })
  await expect(results).toContainText('电机记录'); await expect(results).toContainText('水泵记录')
  expect(queries[0].includeSubtypes).toBe(true)
  await results.getByRole('button', { name: '查看', exact: true }).nth(1).click()
  const dialog = page.getByRole('dialog', { name: '实例详情', exact: true })
  await expect(dialog).toContainText('水泵 · 字段读写权限')
  await expect(dialog).toContainText('900719925474.001')
  await dialog.getByRole('button', { name: '编辑实例', exact: true }).click()
  await dialog.getByLabel('标题的写入方式').selectOption('value')
  await dialog.getByLabel('标题', { exact: true }).fill('水泵记录更新')
  await dialog.getByRole('button', { name: '保存修改', exact: true }).focus()
  await expect(dialog.getByRole('button', { name: '保存修改', exact: true })).toBeFocused()
  await dialog.screenshot({ path: `.cache/inheritance-data-${width}-${theme}.png` })
  await page.keyboard.press('Enter')
  await expect.poll(() => patches.length).toBe(1)
  await dialog.getByRole('button', { name: '删除实例', exact: true }).click()
  await dialog.getByRole('button', { name: '确认删除', exact: true }).click()
  await expect.poll(() => methods.includes('DELETE')).toBe(true)
  expect(paths.every(path => path === '/api/data/schemas/pump/instances/same-id')).toBe(true)
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
