import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { LinkInstance, QuerySpec } from '../src/lib/types'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`关系有效期 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const current = fixture.current.find(item => item.definition.id === 'note-tags')!
  current.definition.link = { ...current.definition.link!, temporal: true, storageBinding: { mode: 'managed' } }
  const queries: QuerySpec[] = [], reads: URL[] = [], updates: unknown[] = [], creates: unknown[] = []
  let edge: LinkInstance = { id: 'edge-one', linkId: 'note-tags', sourceId: 'note-one', targetId: 'tag-one', etag: 'edge-original', validFrom: '2026-12-01T00:00:00.123456Z' }
  await page.route('**/api/metadata/schemas/notes/links*', route => route.fulfill({ json: { data: [{ linkRef: { id: 'note-tags' }, direction: 'out', name: '标记标签', sourceSchemaId: 'notes', targetSchemaId: 'tags', cardinality: 'N:M', storageMode: 'managed', temporal: true }] } }))
  await page.route('**/api/data/**', async route => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname
    const reply = (json: unknown, status = 200) => route.fulfill({ status, json })
    if (path === '/api/data/capabilities') return reply({ backend: 'mysql', operations: ['query'], links: true, temporalLinks: true, maxSortFields: 1, maxPageSize: 100 })
    if (/\/schemas\/[^/]+\/write-capabilities$/.test(path)) return reply({ operations: [] })
    if (path === '/api/data/query/context') return reply({ models: [], hasMore: false })
    if (path === '/api/data/query') {
      const query = request.postDataJSON() as QuerySpec; queries.push(query)
      const schemaId = query.from.schemaId!, model = fixture.current.find(item => item.definition.id === schemaId)!
      return reply({ asOf: query.asOf ?? '2026-12-13T00:00:00.000000Z', fields: model.definition.schema!.properties.filter(p => query.select.includes(p.id)), data: [{ id: schemaId === 'notes' ? 'note-one' : 'tag-one', schemaId, etag: 'record', values: { 'notes-title': '时态关系验证笔记', 'tags-title': '知识图谱' } }], hasMore: false })
    }
    if (path === '/api/data/links/note-tags/write-capabilities') return reply({ temporal: true, linkId: 'note-tags', canQuery: true, canCreate: true, canDelete: true, readableFields: [], writableFields: [], editableFields: [] })
    if (path === '/api/data/links/note-tags/instances') {
      if (request.method() === 'POST') {
        expect(request.headers()['x-csrf-token']).toBe('fixture-csrf')
        creates.push(request.postDataJSON()); return reply(edge, 201)
      }
      reads.push(url)
      return reply({ data: [edge], asOf: url.searchParams.get('allIntervals') ? undefined : url.searchParams.get('asOf') || '2026-12-13T00:00:00.000000Z', hasMore: false })
    }
    if (path === '/api/data/links/note-tags/instances/edge-one/validity') {
      expect(request.method()).toBe('PUT'); expect(request.headers()['if-match']).toBe('"edge-original"')
      expect(request.headers()['x-csrf-token']).toBe('fixture-csrf')
      updates.push(request.postDataJSON()); edge = { ...edge, ...request.postDataJSON(), etag: 'edge-updated' }; return reply(edge)
    }
    return route.fallback()
  })
  await page.setViewportSize({ width, height: 950 }); await page.goto('/#models/note-tags')
  await page.getByRole('button', { name: theme, exact: true }).click()
  const editor = page.getByRole('region', { name: '模型编辑', exact: true })
  await editor.getByRole('tab', { name: '数据映射', exact: true }).click()
  await expect(editor.getByLabel('记录关系有效时间')).toBeChecked()
  await expect(editor.getByLabel('记录关系有效时间')).toBeDisabled()
  await page.goto('/#query'); await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByRole('checkbox', { name: '标题', exact: true }).check()
  await page.getByRole('combobox', { name: '关系查询时点', exact: true }).selectOption('specified')
  await page.getByLabel('指定时点', { exact: true }).fill('2026-12-13T08:00:00.123456+08:00')
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  await page.getByRole('button', { name: '关联数据', exact: true }).click()
  expect(queries[0].asOf).toBe('2026-12-13T00:00:00.123456Z')
  const dialog = page.getByRole('dialog', { name: '关联数据', exact: true })
  await dialog.getByRole('checkbox', { name: '关联字段：标签名称' }).check()
  await dialog.getByRole('button', { name: '维护对象关系', exact: true }).click()
  await dialog.getByRole('combobox', { name: '关系事实范围', exact: true }).selectOption('all')
  await dialog.getByRole('button', { name: '读取已有关系', exact: true }).click()
  await expect(dialog.getByRole('table', { name: '已有关系' })).toContainText('2026-12-01T00:00:00.123456Z')
  expect(reads[0].searchParams.get('allIntervals')).toBe('true')
  await dialog.getByRole('button', { name: '编辑有效期', exact: true }).click()
  await dialog.getByLabel('失效时间（可空）', { exact: true }).fill('2026-12-31T08:00:00.654321+08:00')
  await dialog.getByRole('button', { name: '保存有效期', exact: true }).focus()
  await expect(dialog.getByRole('button', { name: '保存有效期', exact: true })).toBeFocused()
  await dialog.screenshot({ path: `.cache/temporal-${width}-${theme}.png` })
  await page.keyboard.press('Enter')
  await expect.poll(() => updates.length).toBe(1)
  expect(updates[0]).toEqual({ validFrom: '2026-12-01T00:00:00.123456Z', validTo: '2026-12-31T00:00:00.654321Z' })
  await dialog.getByRole('combobox', { name: '关系事实范围', exact: true }).selectOption('asOf')
  await dialog.getByLabel('事实查询时点').fill('2026-12-13T08:00:00+08:00')
  await dialog.getByRole('button', { name: '读取已有关系', exact: true }).click()
  await expect(dialog.getByRole('table', { name: '已有关系' })).toContainText('2026-12-31T00:00:00.654321Z')
  expect(reads.at(-1)!.searchParams.get('asOf')).toBe('2026-12-13T00:00:00.000000Z')
  await dialog.getByRole('button', { name: '读取可关联对象', exact: true }).click()
  await dialog.getByLabel('选择要关联的对象').selectOption('tag-one')
  await dialog.getByLabel('生效时间', { exact: true }).fill('2027-01-01T08:00:00.123456+08:00')
  await dialog.getByRole('button', { name: '添加关系', exact: true }).click()
  await expect.poll(() => creates.length).toBe(1)
  expect(creates[0]).toMatchObject({ sourceId: 'note-one', targetId: 'tag-one', validFrom: '2027-01-01T00:00:00.123456Z' })
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
