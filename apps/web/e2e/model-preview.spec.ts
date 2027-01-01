import { test, expect, type Page } from '@playwright/test'
import type { DefinitionRecord, QueryResult, QuerySpec, SchemaLink } from '../src/lib/types'

// Every API request stays inside this fixture. Preview must never write business data.
async function fixture(page: Page, hierarchy = false, contextSchemaId?: string) {
  const tenantId = 'model-preview-fixture'
  const base = { tenantId, groupId: 'knowledge-group', categoryId: 'knowledge' }
  const current: DefinitionRecord[] = [
    { status: 'active', etag: 'notes-current', definition: { ...base, id: 'notes', kind: 'schema', name: '笔记', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [
      { id: 'title', name: '标题', dataType: 'string' }, { id: 'body', name: '正文', dataType: 'longtext' },
    ] } } },
    { status: 'active', etag: 'tags-current', definition: { ...base, id: 'tags', kind: 'schema', name: '标签', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [
      { id: 'label', name: '标签名称', dataType: 'string' },
    ] } } },
    { status: 'active', etag: 'collections-current', definition: { ...base, id: 'collections', kind: 'schema', name: '知识集合', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [
      { id: 'collection-name', name: '集合名称', dataType: 'string' },
    ] } } },
    { status: 'active', etag: 'note-tags-current', definition: { ...base, id: 'note-tags', kind: 'link', name: '笔记标签', link: {
      sourceSchemaId: 'notes', targetSchemaId: 'tags', forwardName: '标记标签', reverseName: '标记笔记', cardinality: 'N:M', onDelete: 'restrict', storageBinding: { mode: 'managed' },
    } } },
    { status: 'active', etag: 'collection-notes-current', definition: { ...base, id: 'collection-notes', kind: 'link', name: '集合笔记', link: {
      sourceSchemaId: 'collections', targetSchemaId: 'notes', forwardName: '收录笔记', reverseName: '所属集合', cardinality: '1:N', onDelete: 'restrict', storageBinding: { mode: 'managed' },
    } } },
    { status: 'active', etag: 'unbound-current', definition: { ...base, id: 'unbound', kind: 'link', name: '推荐标签', link: {
      sourceSchemaId: 'notes', targetSchemaId: 'tags', forwardName: '推荐标签', reverseName: '推荐笔记', cardinality: 'N:M', onDelete: 'restrict',
    } } },
  ]
  const links: SchemaLink[] = [
    { linkRef: { id: 'note-tags' }, direction: 'out', sourceSchemaId: 'notes', targetSchemaId: 'tags', name: '标记标签', cardinality: 'N:M', hasStorageBinding: true, storageMode: 'managed' },
    { linkRef: { id: 'collection-notes' }, direction: 'in', sourceSchemaId: 'notes', targetSchemaId: 'collections', name: '所属集合', cardinality: 'N:1' },
    { linkRef: { id: 'unbound' }, direction: 'out', sourceSchemaId: 'notes', targetSchemaId: 'tags', name: '推荐标签', cardinality: 'N:M' },
  ]
  const queries: QuerySpec[] = []
  if (hierarchy) {
    current.push({ status: 'active', etag: 'hierarchy', definition: { ...base, id: 'hierarchy', kind: 'link', name: '笔记层级', link: {
      sourceSchemaId: 'notes', targetSchemaId: 'notes', forwardName: '子笔记', reverseName: '父笔记',
      cardinality: '1:N', onDelete: 'restrict', topology: 'tree', contextSchemaId, storageBinding: { mode: 'managed' },
    } } })
    links.unshift({ linkRef: { id: 'hierarchy' }, direction: 'out', sourceSchemaId: 'notes', targetSchemaId: 'notes', name: '子笔记', cardinality: '1:N', topology: 'tree', contextSchemaId })
    links.push({ linkRef: { id: 'outline' }, direction: 'out', sourceSchemaId: 'notes', targetSchemaId: 'notes', name: '提纲分支', cardinality: 'N:M', topology: 'dag', contextSchemaId })
  }
  const writes: string[] = []
  const unhandled: string[] = []
  await page.route('**/api/**', async (route) => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const method = request.method()
    const reply = (json: unknown, status = 200) => route.fulfill({ status, json })
    if (method !== 'GET' && !(path === '/api/data/query' && method === 'POST')) {
      writes.push(`${method} ${path}`)
      return reply({ error: { code: 'read_only_fixture', message: '预览不允许业务写入' } }, 405)
    }
    if (path === '/api/metadata/auth/session') return reply({ user: { id: 'reader', tenantId, username: 'reader', displayName: '预览读者', administrator: false, enabled: true, roleIds: [], etag: 'account' }, expiresAt: Math.floor(Date.now() / 1000) + 3600, csrfToken: 'fixture-csrf' })
    if (path === '/api/metadata/capabilities') return reply({ definitions: ['schema', 'enum', 'link', 'action', 'function'], lifecycle: ['draft', 'active'], schemaModes: ['schema_2_db'], storageLayouts: ['single'] })
    if (path === '/api/data/capabilities') return reply({ backend: 'mysql', maxPageSize: 100, maxSortFields: 1, operations: ['query'], links: true })
    if (path === '/api/data/sources') return reply({ data: [], hasMore: false })
    if (path === '/api/metadata/categories') return reply({ data: [{ id: 'knowledge', tenantId, name: '知识管理' }], hasMore: false })
    if (path === '/api/metadata/groups') return reply({ data: [{ id: 'knowledge-group', tenantId, categoryId: 'knowledge', name: '知识目录' }], hasMore: false })
    if (path === '/api/metadata/definitions') return reply({ data: url.searchParams.get('view') === 'draft' ? [] : current, hasMore: false })
    if (path === '/api/metadata/schemas/notes/links') return reply({ data: links, hasMore: false })
    const target = path.match(/^\/api\/metadata\/definitions\/([^/]+)(\/draft)?$/)
    if (target) {
      const record = target[2] ? undefined : current.find((entry) => entry.definition.id === target[1])
      return record ? reply(record) : reply({ error: { code: 'not_found', message: '未找到草稿' } }, 404)
    }
    if (path === '/api/data/query' && method === 'POST') {
      const spec = request.postDataJSON() as QuerySpec
      queries.push(structuredClone(spec))
      const definition = current.find((entry) => entry.definition.id === spec.from.schemaId)?.definition
      if (!definition?.schema || spec.via?.linkId === 'unbound') return reply({ error: { code: 'invalid_query', message: '未映射关系不可查询' } }, 400)
      const fields = spec.select.map((id) => definition.schema!.properties.find((property) => property.id === id)!).filter(Boolean)
      let rows: { id: string; values: Record<string, string> }[]
      if (!spec.via) rows = spec.page.cursor ? [{ id: 'note-3', values: { title: '第三篇笔记', body: '第三篇正文' } }] : [
        { id: 'note-1', values: { title: '数据库建模', body: '第一篇正文' } }, { id: 'note-2', values: { title: '查询设计', body: '第二篇正文' } },
      ]
      else if (spec.via.linkId === 'note-tags') rows = [{ id: `tag-${spec.via.instanceId}-${spec.page.cursor ? '2' : '1'}`, values: { label: `${spec.via.instanceId} 标签${spec.page.cursor ? '第二页' : '第一页'}` } }]
      else rows = [{ id: `collection-${spec.via.instanceId}-${spec.page.cursor ? '2' : '1'}`, values: { 'collection-name': `${spec.via.instanceId} 集合${spec.page.cursor ? '第二页' : '第一页'}` } }]
      const result: QueryResult = {
        fields,
        data: rows.map((row) => ({ id: row.id, schemaId: definition.id, etag: 'row-current', values: Object.fromEntries(fields.map((field) => [field.id, row.values[field.id]])) })),
        hasMore: !spec.page.cursor,
        ...(!spec.page.cursor ? { nextCursor: spec.via ? `${spec.via.linkId}-${spec.via.instanceId}-page-2` : 'notes-page-2' } : {}),
      }
      return reply(result)
    }
    unhandled.push(`${method} ${path}`)
    return reply({ error: { code: 'unhandled', message: '未定义的隔离接口' } }, 404)
  })
  return { queries, writes, unhandled }
}

for (const width of [1440, 390]) test(`跨模型最短路径在 ${width}px 支持扩展和收起`, async ({ page }) => {
  await page.setViewportSize({ width, height: 860 })
  const { unhandled, writes } = await fixture(page)
  const target = '11111111-1111-4111-8111-111111111111'
  let denied = false
  await page.route('**/api/metadata/schemas/tags/links', route => route.fulfill({ json: { data: [{
    linkRef: { id: 'tag-collection' }, direction: 'out', sourceSchemaId: 'tags', targetSchemaId: 'collections',
    name: '归入集合', cardinality: 'N:1', hasStorageBinding: true, storageMode: 'managed',
  }] } }))
  await page.route('**/api/metadata/schemas/collections/links', route => route.fulfill({ json: { data: [] } }))
  await page.route('**/api/data/links/note-tags/instance-path?*', route => {
    const params = new URL(route.request().url()).searchParams
    expect(Object.fromEntries(params)).toEqual({
      schemaId: 'notes', instanceId: 'note-1', direction: 'out', targetSchemaId: 'collections',
      targetInstanceId: target, depth: '3', additionalLinkId: 'tag-collection',
    })
    if (denied) return route.fulfill({ status: 403, json: { code: 'forbidden', message: '当前无权读取关系' } })
    return route.fulfill({ json: {
      pathStatus: 'found', truncated: false,
      nodes: [{ schemaId: 'notes', id: 'note-1', depth: 0 }, { schemaId: 'tags', id: target, depth: 1 }, { schemaId: 'collections', id: target, depth: 2 }],
      edges: [{ linkId: 'note-tags', sourceId: 'note-1', targetId: target }, { linkId: 'tag-collection', sourceId: target, targetId: target }],
    } })
  })
  await page.goto('/#models/notes')
  await page.getByRole('tab', { name: '数据预览', exact: true }).click()
  await page.getByRole('button', { name: '预览记录 note-1', exact: true }).click()
  const summary = page.getByText('跨模型最短路径', { exact: true })
  await summary.focus()
  await expect(summary).toBeFocused()
  await summary.press('Enter')
  const search = page.getByRole('region', { name: '跨模型路径查询' })
  const choose = search.getByRole('combobox', { name: '加入关系' })
  await choose.selectOption('note-tags')
  await choose.selectOption('tag-collection')
  await search.getByRole('combobox', { name: '遍历层数' }).selectOption('3')
  const field = search.getByRole('textbox', { name: '目标记录 ID' })
  const run = search.getByRole('button', { name: '查找最短路径' })
  await field.fill('invalid')
  await expect(run).toBeDisabled()
  await field.fill(target)
  const list = search.getByRole('list')
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await run.scrollIntoViewIfNeeded()
    await run.focus()
    await expect(run).toBeFocused()
    await run.press('Enter')
    await expect(search.getByRole('status')).toContainText('可见最短路径 2 跳')
    await expect(list.getByRole('listitem')).toHaveCount(3)
    await expect(list.getByRole('listitem').last()).toContainText('归入集合 → 知识集合')
    await expect(list.getByText(target, { exact: true })).toHaveCount(2)
    await list.scrollIntoViewIfNeeded()
    await expect(list).toBeInViewport()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    expect(await search.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    await search.screenshot({ path: `.cache/instance-path-${width}-${theme}.png` })
  }
  denied = true
  await run.click()
  await expect(search.getByRole('alert')).toContainText('当前无权读取关系')
  await expect(list).toHaveCount(0)
  await search.getByRole('button', { name: '撤回上一条' }).click()
  await expect(field).toHaveValue('')
  await expect(search.getByRole('combobox', { name: '目标模型' })).toHaveValue('tags')
  await summary.click()
  await expect(search).toHaveCount(0)
  expect(writes).toEqual([])
  expect(unhandled).toEqual([])
})

for (const width of [1440, 390]) test(`实例关系图在 ${width}px 可按层浏览`, async ({ page }) => {
  await page.setViewportSize({ width, height: 900 })
  await fixture(page, true)
  let denied = false
  const destination = '11111111-1111-4111-8111-111111111111'
  let pathStatus = 'found'
  await page.route('**/api/data/links/hierarchy/neighborhood?*', (route) => {
    const params = new URL(route.request().url()).searchParams
    expect(params.get('instanceId')).toBe('note-1')
    expect(params.get('direction')).toBe('out')
    expect(params.get('depth')).toBe('4')
    expect(params.getAll('additionalLinkId')).toEqual(['outline'])
    if (denied) return route.fulfill({ status: 403, json: { code: 'forbidden', message: '当前无权读取关系' } })
    const target = params.get('targetInstanceId')
    if (target) {
      expect(target).toBe(destination)
      if (pathStatus !== 'found') return route.fulfill({ json: {
        pathStatus, nodes: [{ id: 'note-1', depth: 0 }], edges: [], truncated: false,
      } })
    }
    const leaf = target ?? 'note-leaf'
    return route.fulfill({ json: {
      ...(target ? { pathStatus } : {}),
      nodes: [{ id: 'note-1', depth: 0 }, { id: 'note-child', depth: 1 }, { id: leaf, depth: 2 }],
      edges: [{ sourceId: 'note-1', targetId: 'note-child', linkId: 'hierarchy' }, { sourceId: 'note-child', targetId: leaf, linkId: 'outline' }], truncated: false,
    } })
  })
  await page.goto('/#models/notes')
  await page.getByRole('tab', { name: '数据预览', exact: true }).click()
  await page.getByRole('button', { name: '预览记录 note-1', exact: true }).click()
  const graph = page.getByRole('region', { name: '后代关系图', exact: true })
  await graph.getByRole('combobox', { name: '遍历层数' }).selectOption('4')
  const include = graph.getByRole('checkbox', { name: '提纲分支' })
  await include.focus()
  await include.press('Space')
  await expect(include).toBeChecked()
  const run = graph.getByRole('button', { name: '查看后代关系图' })
  await run.focus()
  await expect(run).toBeFocused()
  await page.keyboard.press('Enter')
  const input = graph.getByRole('textbox', { name: '目标记录 ID' })
  const search = graph.getByRole('button', { name: '查找最短路径' })
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await expect(graph.getByRole('status')).toContainText('直接关联 1 条 · 间接关联 1 条')
    await graph.getByText('查看记录标识和关系', { exact: true }).click()
    await expect(graph.getByText('note-leaf', { exact: true })).toBeVisible()
    await expect(graph.getByRole('listitem').filter({ hasText: '提纲分支' })).toBeVisible()
    await input.fill('invalid')
    await expect(input).toBeFocused()
    await expect(search).toBeDisabled()
    await expect(graph.locator('canvas')).toHaveCount(0)
    await input.fill(destination)
    await search.focus()
    await expect(search).toBeFocused()
    pathStatus = 'found'
    await search.press('Enter')
    await expect(graph.getByRole('status')).toContainText('最短路径 2 跳')
    const canvas = graph.getByRole('region', { name: '滚动查看关系图' })
    await canvas.focus()
    await expect(canvas).toBeFocused()
    await graph.getByText('查看记录标识和关系', { exact: true }).click()
    await expect(graph.getByText(destination, { exact: true })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    pathStatus = 'depth_limit'
    await search.click()
    await expect(graph.getByRole('status')).toContainText('已达到 4 层上限')
    await expect(graph.locator('canvas')).toHaveCount(0)
    pathStatus = 'unreachable'
    await search.click()
    await expect(graph.getByRole('status')).toContainText('没有到达目标的可见路径')
    await input.fill('')
    await run.click()
  }
  denied = true
  await run.click()
  await expect(graph.getByRole('alert')).toContainText('当前无权读取关系')
  await expect(graph.locator('canvas')).toHaveCount(0)
})

for (const width of [1440, 390]) test(`关系预览在 ${width}px 切换业务上下文`, async ({ page }) => {
  await page.setViewportSize({ width, height: 900 })
  const { queries } = await fixture(page, true, 'collections')
  const requested: string[] = []
  await page.route('**/api/data/links/hierarchy/neighborhood?*', route => {
    const context = new URL(route.request().url()).searchParams.get('contextId')!
    requested.push(context)
    return route.fulfill({ json: { nodes: [{ id: 'note-1', depth: 0 }, { id: context, depth: 1 }],
      edges: [{ sourceId: 'note-1', targetId: context }], truncated: false } })
  })
  await page.goto('/#models/notes')
  await page.getByRole('tab', { name: '数据预览', exact: true }).click()
  await page.getByRole('button', { name: '预览记录 note-1', exact: true }).click()
  const input = page.getByRole('textbox', { name: '上下文实例 ID' })
  const graph = page.getByRole('region', { name: '后代关系图', exact: true })
  await expect(graph).toHaveCount(0)
  for (const [index, theme] of ['精密白', '深空蓝'].entries()) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    const context = `11111111-1111-4111-8111-11111111111${index}`
    await input.focus()
    await expect(input).toBeFocused()
    await input.fill(context)
    await expect(graph.locator('canvas')).toHaveCount(0)
    await expect.poll(() => queries.filter(q => q.via?.linkId === 'hierarchy').at(-1)?.via?.contextId).toBe(context)
    await graph.getByRole('button', { name: '查看后代关系图' }).click()
    await graph.getByText('查看记录标识和关系', { exact: true }).click()
    await expect(graph.getByText(context, { exact: true })).toBeVisible()
    expect(requested.at(-1)).toBe(context)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  }
})

test('数据预览自动读取当前数据，按记录查询双向 Link 并独立分页且保持只读', async ({ page }) => {
  const state = await fixture(page)
  const errors: string[] = []
  page.on('pageerror', (error) => errors.push(error.message))
  await page.goto('/#models/notes')
  const editor = page.getByRole('region', { name: '模型编辑', exact: true })
  await expect(editor.getByRole('tab', { name: '数据预览', exact: true })).toBeVisible()
  expect(state.queries).toEqual([])
  await editor.getByRole('tab', { name: '数据预览', exact: true }).click()
  const preview = editor.getByRole('region', { name: '模型数据预览', exact: true })
  await expect(preview.getByRole('table', { name: '对象数据预览', exact: true })).toBeVisible()
  const out = preview.getByRole('region', { name: '关联预览：标记标签（正向）', exact: true })
  const incoming = preview.getByRole('region', { name: '关联预览：所属集合（反向）', exact: true })
  await expect(out.getByRole('cell', { name: 'note-1 标签第一页', exact: true })).toBeVisible()
  await expect(incoming.getByRole('cell', { name: 'note-1 集合第一页', exact: true })).toBeVisible()
  expect(state.queries.find((query) => !query.via)).toEqual({ from: { schemaId: 'notes' }, select: ['title'], page: { limit: 10 } })
  expect(state.queries.find((query) => query.via?.linkId === 'note-tags')).toEqual({ from: { schemaId: 'tags' }, via: { linkId: 'note-tags', direction: 'out', instanceId: 'note-1' }, select: ['label'], page: { limit: 5 } })
  expect(state.queries.find((query) => query.via?.linkId === 'collection-notes')).toEqual({ from: { schemaId: 'collections' }, via: { linkId: 'collection-notes', direction: 'in', instanceId: 'note-1' }, select: ['collection-name'], page: { limit: 5 } })
  const unbound = preview.getByRole('region', { name: '关联预览：推荐标签（正向）', exact: true })
  await expect(unbound.getByText('尚未配置关系数据映射', { exact: true })).toBeVisible()
  await expect(unbound.getByRole('link', { name: '配置“推荐标签”', exact: true })).toHaveAttribute('href', '#models/unbound')
  expect(state.queries.filter((query) => query.via?.linkId === 'unbound')).toEqual([])

  await out.getByRole('button', { name: '关联下一页', exact: true }).click()
  await expect(out.getByRole('cell', { name: 'note-1 标签第二页', exact: true })).toBeVisible()
  await expect(incoming.getByRole('cell', { name: 'note-1 集合第一页', exact: true })).toBeVisible()
  expect(state.queries.at(-1)?.page).toEqual({ limit: 5, cursor: 'note-tags-note-1-page-2' })
  await incoming.getByRole('button', { name: '关联下一页', exact: true }).click()
  await expect(incoming.getByRole('cell', { name: 'note-1 集合第二页', exact: true })).toBeVisible()
  expect(state.queries.at(-1)?.page).toEqual({ limit: 5, cursor: 'collection-notes-note-1-page-2' })
  await expect(preview.getByRole('table', { name: '对象数据预览', exact: true }).getByRole('cell', { name: '数据库建模', exact: true })).toBeVisible()

  await preview.getByRole('button', { name: '预览记录 note-2', exact: true }).click()
  await expect(out.getByRole('cell', { name: 'note-2 标签第一页', exact: true })).toBeVisible()
  await expect(incoming.getByRole('cell', { name: 'note-2 集合第一页', exact: true })).toBeVisible()
  await expect(preview.getByText('note-1 标签第二页', { exact: true })).toHaveCount(0)
  expect([...new Set(state.queries.filter((query) => query.via?.instanceId === 'note-2').map((query) => query.via?.linkId))].sort()).toEqual(['collection-notes', 'note-tags'])
  expect(state.queries.filter((query) => query.via?.instanceId === 'note-2').every((query) => !query.page.cursor)).toBe(true)
  await preview.getByRole('button', { name: '预览下一页', exact: true }).click()
  await expect(preview.getByRole('button', { name: '预览记录 note-3', exact: true })).toBeVisible()
  await expect(out.getByRole('cell', { name: 'note-3 标签第一页', exact: true })).toBeVisible()
  expect(state.queries.find((query) => !query.via && query.page.cursor)?.page).toEqual({ limit: 10, cursor: 'notes-page-2' })
  await expect(preview.getByRole('button', { name: '预览下一页', exact: true })).toBeDisabled()
  await expect(preview.getByRole('button', { name: '预览上一页', exact: true })).toBeEnabled()
  await expect(preview.getByRole('button', { name: /新增|保存|删除|创建关系/ })).toHaveCount(0)
  expect(state.writes).toEqual([])
  expect(state.unhandled).toEqual([])
  expect(errors).toEqual([])
})

test('数据和关联预览在390px保持页面宽度，字段调整不会写入或自动请求数据', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  const state = await fixture(page)
  await page.goto('/#models/notes')
  const editor = page.getByRole('region', { name: '模型编辑', exact: true })
  await editor.getByRole('tab', { name: '数据预览', exact: true }).click()
  const preview = editor.getByRole('region', { name: '模型数据预览', exact: true })
  await expect(preview.getByRole('cell', { name: 'note-1 标签第一页', exact: true })).toBeVisible()
  await expect(preview.getByRole('cell', { name: 'note-1 集合第一页', exact: true })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await preview.locator('summary').filter({ hasText: /^预览字段/ }).click()
  const queryCount = state.queries.length
  await preview.getByLabel('预览字段：正文', { exact: true }).check()
  expect(state.queries).toHaveLength(queryCount)
  await expect(preview.getByRole('table', { name: '对象数据预览', exact: true })).toHaveCount(0)
  await expect(preview.getByText('选择上方记录后，在这里预览它的关联数据。', { exact: true })).toBeVisible()
  await preview.getByRole('button', { name: '加载预览', exact: true }).click()
  await expect(preview.getByRole('table', { name: '对象数据预览', exact: true }).getByRole('cell', { name: '第一篇正文', exact: true })).toBeVisible()
  expect(state.queries.filter((query) => !query.via).at(-1)?.select).toEqual(['title', 'body'])
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(state.writes).toEqual([])
  expect(state.unhandled).toEqual([])
})
