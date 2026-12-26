import { expect, test, type Page } from '@playwright/test'
import type { DefinitionRecord } from '../src/lib/types'

async function fixture(page: Page, external?: 'forward' | 'reverse', backend: 'mysql' | 'postgresql' = 'mysql') {
  const base = { tenantId: 'search-test', categoryId: 'knowledge', groupId: 'group' }
  const model: DefinitionRecord = { status: 'active', etag: 'model', definition: { ...base, id: 'notes', name: '知识笔记', kind: 'schema',
    schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [
      { id: 'title', name: '标题', dataType: 'string' }, { id: 'body', name: '正文', dataType: 'longtext', nullable: true },
    ], indexes: [{ id: 'index', name: '正文检索', type: 'fulltext', fieldIds: ['body'], unique: false }] } } }
  if (external) {
    model.definition.schema!.mode = external === 'forward' ? 'schema_2_db' : 'db_2_schema'
    model.definition.schema!.storageBinding = { dataSourceId: 'source', table: 'notes', idColumn: 'id' }
    model.definition.schema!.properties.forEach(field => { field.mapping = { dataSourceId: 'source', column: field.id } })
  }
  const requests: unknown[] = []
  const saved: DefinitionRecord['definition'][] = []
  const unhandled: string[] = []
  let rebuilds = 0
  await page.route('**/api/**', async route => {
    const url = new URL(route.request().url()), path = url.pathname
    const reply = (json: unknown, status = 200) => route.fulfill({ status, json })
    if (path === '/api/metadata/auth/session') return reply({ user: { id: 'user', tenantId: base.tenantId, username: 'reader', displayName: '检索读者', enabled: true, administrator: false, roleIds: [], etag: 'account' }, csrfToken: 'fixture-csrf', expiresAt: 9999999999 })
    if (path === '/api/metadata/capabilities') return reply({ definitions: ['schema'], lifecycle: ['draft', 'active'], schemaModes: ['schema_2_db', 'db_2_schema'], storageLayouts: ['single'] })
    if (path === '/api/data/capabilities') return reply({ backend, operations: ['query'], maxPageSize: 100, maxSortFields: 1 })
    if (path === '/api/execution/capabilities') return reply({})
    if (path === '/api/metadata/categories') return reply({ data: [{ id: 'knowledge', name: '知识', tenantId: base.tenantId }], hasMore: false })
    if (path === '/api/metadata/groups') return reply({ data: [{ id: 'group', name: '笔记', ...base }], hasMore: false })
    if (path === '/api/metadata/definitions') return reply({ data: url.searchParams.get('view') === 'draft' ? [] : [model], hasMore: false })
    if (path === '/api/metadata/definitions/notes') return reply(model)
    if (path === '/api/metadata/definitions/notes/draft') {
      if (route.request().method() === 'PUT') {
        expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
        saved.push(route.request().postDataJSON())
        return reply({ definition: saved.at(-1), status: 'draft', hasCurrent: true, etag: 'saved-draft' })
      }
      return reply({}, 404)
    }
    if (path === '/api/data/schemas/notes/storage-mapping') return reply({ schemaId: 'notes', definitionETag: 'model', properties: [] })
    if (path === '/api/data/schemas/notes/search-index/rebuild') {
      expect(route.request().headers()['if-match']).toBe('"model"')
      expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
      rebuilds++
      return reply({ schemaId: 'notes', status: 'ready' })
    }
    if (path === '/api/data/query/context') {
      const notes = { schemaId: 'notes', name: '知识笔记', categoryId: 'knowledge', category: '知识', fields: [{ id: 'body', name: '正文', dataType: 'longtext', searchable: true }] }
      const managed = { ...notes, schemaId: 'platform', name: '平台资料' }
      return reply({ models: external ? [notes, managed] : [notes] })
    }
    if (path === '/api/data/saved-queries') return reply({ data: [], hasMore: false })
    if (path === '/api/data/sources') return reply({ data: external ? [{ id: 'source', name: '知识库来源', driver: 'mysql', enabled: true }] : [], hasMore: false })
    if (path === '/api/data/sources/source/tables') return reply({ data: [], hasMore: false })
    if (path === '/api/data/search') {
      expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
      const body = route.request().postDataJSON()
      requests.push(body)
      const managed = external && body.cursor
      return reply({ data: [{ id: body.cursor ? 'two' : 'one', schemaId: managed ? 'platform' : 'notes', schemaName: managed ? '平台资料' : '知识笔记', fields: [{ fieldId: 'body', name: '正文', fragments: [{ text: '研究', match: false }, { text: '知识图谱', match: true }, { text: '<img src=x onerror=alert(1)>', match: false }] }] }], hasMore: !body.cursor, nextCursor: body.cursor ? undefined : 'page-two' })
    }
    unhandled.push(path)
    return reply({}, 404)
  })
  return { requests, saved, unhandled, rebuilds: () => rebuilds }
}

for (const width of [1440, 390]) for (const theme of ['deep', 'light']) {
  test(`全文检索与安全高亮 ${width}px ${theme}`, async ({ page }) => {
    const errors: string[] = []
    page.on('pageerror', error => errors.push(error.message))
    const state = await fixture(page)
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/#query')
    if (theme === 'light') await page.getByRole('button', { name: '精密白', exact: true }).click()
    await page.getByRole('button', { name: '全文检索', exact: true }).click()
    const panel = page.getByRole('region', { name: '全文检索', exact: true })
    await panel.getByLabel('知识笔记').check()
    await panel.getByLabel('关键词').fill('知识图谱')
    await page.keyboard.press('Tab')
    await expect(panel.getByRole('button', { name: '搜索', exact: true })).toBeFocused()
    await page.keyboard.press('Enter')
    await expect(panel.locator('mark')).toHaveText('知识图谱')
    await expect(panel.getByText('<img src=x onerror=alert(1)>', { exact: true })).toBeVisible()
    expect(await panel.locator('img').count()).toBe(0)
    await panel.getByRole('button', { name: '下一页', exact: true }).click()
    await expect.poll(() => state.requests.length).toBe(2)
    expect(state.requests[1]).toMatchObject({ text: '知识图谱', schemaIds: ['notes'], cursor: 'page-two', categoryId: 'knowledge' })
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await panel.screenshot({ path: `.cache/search-${width}-${theme}.png` })
    expect(state.unhandled).toEqual([])
    expect(errors).toEqual([])
  })

  test(`全文索引配置与重建 ${width}px ${theme}`, async ({ page }) => {
    const state = await fixture(page)
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/#models/notes')
    if (theme === 'light') await page.getByRole('button', { name: '精密白', exact: true }).click()
    await page.getByRole('tab', { name: '属性配置', exact: true }).click()
    await page.getByRole('button', { name: '编辑对象属性第2项', exact: true }).click()
    const editor = page.getByRole('dialog', { name: '编辑属性', exact: true })
    const hint = editor.getByText(/符合条件的文本可配置全文索引/)
    await hint.scrollIntoViewIfNeeded()
    await expect(hint).toBeVisible()
    expect(await editor.evaluate(element => element.scrollWidth <= element.clientWidth + 1)).toBe(true)
    const cancel = editor.getByRole('button', { name: '取消', exact: true })
    await cancel.focus()
    await expect(cancel).toBeFocused()
    await page.keyboard.press('Enter')
    await expect(editor).toBeHidden()
    await page.getByRole('tab', { name: '索引信息', exact: true }).click()
    await expect(page.getByLabel('索引1第一个属性')).toHaveValue('body')
    await expect(page.getByLabel('索引1第二个属性')).toBeDisabled()
    const button = page.getByRole('button', { name: '重建全文索引', exact: true })
    await button.focus()
    await expect(button).toBeFocused()
    page.once('dialog', dialog => dialog.accept())
    await page.keyboard.press('Enter')
    await expect(page.getByText('全文索引已重建。', { exact: true })).toBeVisible()
    expect(state.rebuilds()).toBe(1)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await page.screenshot({ path: `.cache/search-index-${width}-${theme}.png`, fullPage: true })
    expect(state.unhandled).toEqual([])
  })

  test(`PostgreSQL 平台与外部 MySQL 全文续页 ${width}px ${theme}`, async ({ page }) => {
    const state = await fixture(page, 'reverse', 'postgresql')
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/#query')
    if (theme === 'light') await page.getByRole('button', { name: '精密白', exact: true }).click()
    await page.getByRole('button', { name: '全文检索', exact: true }).click()
    const panel = page.getByRole('region', { name: '全文检索', exact: true })
    for (const name of ['知识笔记', '平台资料']) await expect(panel.getByLabel(name)).toBeChecked()
    await panel.getByLabel('关键词').fill('知识图谱')
    await panel.getByRole('button', { name: '搜索', exact: true }).click()
    await expect(panel.getByRole('button', { name: '知识笔记 · 打开记录' })).toBeVisible()
    await panel.getByRole('button', { name: '下一页', exact: true }).click()
    await expect(panel.getByRole('button', { name: '平台资料 · 打开记录' })).toBeVisible()
    await expect(panel.getByRole('button', { name: '下一页', exact: true })).toHaveCount(0)
    const query = { text: '知识图谱', schemaIds: ['notes', 'platform'], categoryId: 'knowledge' }
    expect(state.requests).toMatchObject([query, { ...query, cursor: 'page-two' }])
    expect(state.unhandled).toEqual([])
  })

  for (const backend of ['mysql', 'postgresql'] as const)
  for (const direction of ['reverse', 'forward'] as const) test(`${backend} 外部${direction}全文索引配置 ${width}px ${theme}`, async ({ page }) => {
    const state = await fixture(page, direction, backend)
    await page.setViewportSize({ width, height: 900 })
    await page.goto('/#models/notes')
    if (theme === 'light') await page.getByRole('button', { name: '精密白', exact: true }).click()
    await page.getByRole('tab', { name: '索引信息', exact: true }).click()
    await expect(page.getByText(direction === 'forward' ? /外部正向 MySQL 支持单主表全文索引/ : /发布不会创建或重建来源索引/)).toBeVisible()
    await expect(page.getByRole('button', { name: '重建全文索引', exact: true })).toHaveCount(0)
    await page.getByRole('button', { name: '添加索引', exact: true }).click()
    await page.getByLabel('索引2名称').fill('标题检索')
    const row = page.locator('.model-index-row').nth(1)
    await row.getByLabel('索引2类型', { exact: true }).selectOption('fulltext')
    await page.getByLabel('索引2第一个属性').selectOption('title')
    await expect(page.getByLabel('索引2第二个属性')).toBeDisabled()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await page.getByRole('button', { name: '保存草稿', exact: true }).scrollIntoViewIfNeeded()
    await expect(page.getByRole('button', { name: '保存草稿', exact: true })).toBeEnabled()
    await page.evaluate(() => window.scrollTo(0, 0))
    await page.screenshot({ path: `.cache/search-external-${backend === 'mysql' ? '' : 'pg-'}${direction}-${width}-${theme}.png`, fullPage: true })
    await page.getByRole('button', { name: '保存草稿', exact: true }).click()
    await expect.poll(() => state.saved.length).toBe(1)
    expect(state.saved[0].schema?.mode).toBe(direction === 'forward' ? 'schema_2_db' : 'db_2_schema')
    expect(state.saved[0].schema?.indexes?.at(-1)).toMatchObject({ type: 'fulltext', fieldIds: ['title'] })
    expect(state.rebuilds()).toBe(0)
    expect(state.unhandled).toEqual([])
  })
}
