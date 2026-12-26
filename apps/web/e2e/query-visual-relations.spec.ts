import { createHash } from 'node:crypto'
import { test, expect, type Page } from '@playwright/test'
import type { DefinitionRecord, OntologySQLRequest, QueryContextModel, QueryPathsRequest, QuerySpec, RowQueryNode, SavedQuery, SavedQueryInput } from '../src/lib/types'

// Browser interaction and CodeMirror are real; all service responses are isolated.
const categoryId = 'business', tenantId = 'visual-query-fixture'
const models: QueryContextModel[] = [
  { schemaId: 'orders', categoryId, category: '业务', name: '订单', fields: [{ id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 6, filterable: true, sortable: true }] },
  { schemaId: 'customers', categoryId, category: '业务', name: '客户', fields: [{ id: 'name', name: '名称', dataType: 'string', filterable: true, sortable: true }] },
  { schemaId: 'teams', categoryId, category: '业务', name: '团队', fields: [{ id: 'name', name: '名称', dataType: 'string', filterable: true, sortable: true }] },
]
const links = [
  { id: 'order-customer', name: '订单客户', sourceSchemaId: 'orders', targetSchemaId: 'customers' },
  { id: 'customer-team', name: '客户团队', sourceSchemaId: 'customers', targetSchemaId: 'teams' },
  { id: 'customer-parent', name: '上级客户', sourceSchemaId: 'customers', targetSchemaId: 'customers' },
]
const modelFor = (schemaId: string) => models.find((model) => model.schemaId === schemaId)!
function queryFor(request: OntologySQLRequest): QuerySpec {
  const root = /FROM "业务"\."([^"]+)" AS "([^"]+)"/.exec(request.text)!
  const nodes: RowQueryNode[] = [{ id: 'n0', schemaId: models.find((model) => model.name === root[1])!.schemaId, alias: root[2] }]
  const joins = Array.from(request.text.matchAll(/(LEFT )?JOIN LINK "([^"]+)" VIA "业务"\."([^"]+)" DIRECTION (OUT|IN) AS "([^"]+)"/g), ([, left, fromAlias, linkName, direction, alias]) => {
    const link = links.find((item) => item.name === linkName)!, from = nodes.find((node) => node.alias === fromAlias)!
    const to = `n${nodes.length}`
    nodes.push({ id: to, alias, schemaId: direction === 'OUT' ? link.targetSchemaId : link.sourceSchemaId })
    return { ...(left ? { type: 'left' as const } : {}), from: from.id, to, linkId: link.id, direction: direction.toLowerCase() as 'out' | 'in' }
  })
  const reference = (alias: string, name: string) => {
    const node = nodes.find((item) => item.alias === alias)!, field = modelFor(node.schemaId).fields.find((item) => item.name === name)!
    return joins.length ? `${node.id}.${field.id}` : field.id
  }
  const select = Array.from(request.text.split('FROM')[0].matchAll(/"([^"]+)"\."([^"]+)"/g), ([, alias, name]) => reference(alias, name))
  const predicate = /WHERE\s*\(*"([^"]+)"\."([^"]+)"\s*>=\s*:([\p{L}\p{N}_]+)/u.exec(request.text)
  const where = predicate ? { op: 'and', args: [{ op: 'gte', field: reference(predicate[1], predicate[2]), value: request.parameters?.[predicate[3]] ?? '0' }] } : undefined
  const matching = /WHERE (NOT )?EXISTS \(SELECT 1 FROM LINK "订单"\."客户"\)/.exec(request.text)
  const relation: QuerySpec['relation'] = matching ? { linkId: 'order-customer', direction: 'out', operator: matching[1] ? 'not_exists' : 'exists' } : undefined
  const measures = Array.from(request.text.split('FROM')[0].matchAll(/COUNT\((DISTINCT )?(\*|"([^"]+)")\) AS "([^"]+)"/g), ([, distinct, , alias, name], index) => ({
    id: `m${index}`, op: distinct ? 'countDistinct' as const : 'count' as const, name, ...(alias ? { field: nodes.find((node) => node.alias === alias)!.id } : {}),
  }))
  return { from: { schemaId: nodes[0].schemaId }, ...(joins.length ? { rows: { nodes, joins } } : {}), ...(relation ? { relation } : {}), select: measures.length ? [] : select, ...(measures.length ? { aggregate: { groupBy: select, measures } } : {}), ...(where ? { where } : {}), page: { limit: Number(/LIMIT (\d+)/.exec(request.text)?.[1] ?? 25) } }
}
function resultFor(query: QuerySpec) {
  const fields = (query.aggregate?.groupBy ?? query.select).map((reference) => {
    const [nodeId, fieldId] = query.rows ? reference.split('.') : ['n0', reference]
    const node = query.rows?.nodes.find((item) => item.id === nodeId) ?? { schemaId: query.from.schemaId!, alias: modelFor(query.from.schemaId!).name }
    const field = modelFor(node.schemaId).fields.find((item) => item.id === fieldId)!
    return { ...field, id: reference, name: query.rows ? `${node.alias}.${field.name}` : field.name }
  })
  const values = (index: number) => Object.fromEntries(fields.map((field) => [field.id, field.dataType === 'decimal' ? '9007199254740993.000001' : `客户${index}`]))
  if (query.aggregate) {
    const metrics = query.aggregate.measures.map((item) => ({ id: item.id, name: item.name || item.id, dataType: 'int64' }))
    return { data: [], fields: [...fields, ...metrics], aggregateMode: true, aggregateRows: [{ values: { ...values(1), ...Object.fromEntries(metrics.map((item) => [item.id, '7'])) } }], hasMore: !query.page.cursor, ...(!query.page.cursor ? { nextCursor: 'aggregate-cursor' } : {}) }
  }
  return query.rows ? { data: [], fields, rowMode: true, rows: [1, 2].map((index) => ({ id: `row-${index}`, values: values(index), entities: query.rows!.nodes.map((node) => ({ nodeId: node.id, schemaId: node.schemaId, instanceId: node.id === 'n0' ? 'same-root' : `${node.id}-${index}` })) })), hasMore: !query.page.cursor, ...(!query.page.cursor ? { nextCursor: 'row-cursor' } : {}) } : { data: [{ id: 'root', schemaId: query.from.schemaId, values: values(1), etag: 'instance' }], fields, hasMore: false }
}
async function fixture(page: Page, relationFilter = false, recordLifecycle = false, mappedCSV = false, csvReplacement = false) {
  const definitions: DefinitionRecord[] = models.map((model) => ({ etag: model.schemaId, status: 'active', definition: { id: model.schemaId, tenantId, categoryId, groupId: 'group', kind: 'schema', name: model.name, schema: { mode: 'schema_2_db', storageLayout: 'single', properties: model.fields } } }))
  const records = new Map<string, SavedQuery>()
  if (csvReplacement) {
    const schema = definitions[0].definition.schema!
    schema.properties = [...schema.properties, { ...schema.properties[0], id: 'new-amount', name: '新金额' }]
  }
  if (mappedCSV) {
    const schema = definitions[0].definition.schema!
    schema.mode = 'db_2_schema'
    schema.storageBinding = { dataSourceId: 'source', table: 'orders', idColumn: 'id' }
  }
  if (recordLifecycle) definitions[0].definition.schema!.lifecycle = {
    initialStageId: 'ready', stages: [{ id: 'ready', name: '待办' }, { id: 'done', name: '完成' }],
    transitions: [{ id: 'move', name: '完成办理', from: 'ready', to: 'done' }],
  }
  const state = { queries: [] as QuerySpec[], paths: [] as QueryPathsRequest[], creates: [] as SavedQueryInput[], executes: [] as { parameters: Record<string, unknown>; cursor?: string }[], errors: [] as string[], unexpected: [] as string[], deny: false, denyContext: false }
  page.on('pageerror', (error) => state.errors.push(error.message))
  await page.route('**/api/**', async (route) => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname, method = request.method()
    const reply = (json: unknown, status = 200) => route.fulfill({ status, json })
    if (method === 'GET') {
      if (path === '/api/metadata/auth/session') return reply({ user: { id: 'reader', tenantId, username: 'reader', displayName: '查询用户', administrator: false, enabled: true, roleIds: [], etag: 'user' }, expiresAt: Math.floor(Date.now() / 1000) + 3600, csrfToken: 'fixture' })
      if (path === '/api/metadata/capabilities') return reply({ definitions: ['schema', 'enum', 'link', 'action', 'function'], lifecycle: ['draft', 'active'], schemaModes: ['schema_2_db'], storageLayouts: ['single'] })
      if (path === '/api/data/capabilities') return reply({ backend: 'mysql', maxPageSize: 100, maxSortFields: 1, operations: ['query'], rowQueries: true, rowAggregates: true, leftRowQueries: true, maxRowJoins: 4, savedQueries: true, ...(mappedCSV ? { mappedCSVImports: true, multiSourceCSVImports: true } : {}), ...(relationFilter ? { relationFilter: 'managed-one-hop' } : {}) })
      if (relationFilter && path === '/api/metadata/schemas/orders/links') return reply({ data: [{ linkRef: { id: 'order-customer' }, direction: 'out', name: '客户', sourceSchemaId: 'orders', targetSchemaId: 'customers', storageMode: 'managed', hasStorageBinding: true }] })
      if (path === '/api/data/sources') return reply({ data: [], hasMore: false })
      if (path === '/api/metadata/auth/connections') return reply({ data: [], hasMore: false })
      if (/^\/api\/data\/schemas\/[^/]+\/write-capabilities$/.test(path)) return reply({ schemaId: path.split('/')[4], operations: [] })
      if (path === '/api/metadata/categories') return reply({ data: [{ id: categoryId, tenantId, name: '业务' }], hasMore: false })
      if (path === '/api/metadata/groups') return reply({ data: [{ id: 'group', categoryId, tenantId, name: '业务模型' }], hasMore: false })
      if (path === '/api/metadata/definitions') return reply({ data: url.searchParams.get('view') === 'draft' ? [] : definitions, hasMore: false })
      if (path.startsWith('/api/metadata/definitions/')) {
        const link = links.find((item) => item.id === path.split('/').at(-1))
        if (link) return reply({ etag: link.id, status: 'active', definition: { id: link.id, tenantId, categoryId, groupId: 'group', kind: 'link', name: link.name, link } })
      }
      if (path === '/api/data/query/context') return state.denyContext ? reply({ error: { code: 'forbidden', message: '模型查询权限已撤销' } }, 403) : reply({ models: models.filter((model) => !url.searchParams.get('schemaId') || model.schemaId === url.searchParams.get('schemaId')) })
    }
    if (path === '/api/data/saved-queries') {
      if (method === 'GET') return reply({ data: [...records.values()].map(({ id, name, etag, createdAt, updatedAt }) => ({ id, name, etag, createdAt, updatedAt })), hasMore: false })
      const input = request.postDataJSON() as SavedQueryInput; state.creates.push(input)
      const record = { ...input, id: 'saved-rows', etag: 'created', createdAt: '2026-11-16T00:00:00Z', updatedAt: '2026-11-16T00:00:00Z' }
      records.set(record.id, record); return reply(record, 201)
    }
    if (path === '/api/data/saved-queries/saved-rows') return reply(records.get('saved-rows'))
    if (path === '/api/data/saved-queries/saved-rows/execute') {
      if (state.deny) return reply({ code: 'forbidden', message: '关联查询权限已撤销' }, 403)
      const body = request.postDataJSON(); state.executes.push(body)
      const query = records.get('saved-rows')!.query
      return reply(resultFor({ ...query, page: { ...query.page, ...(body.cursor ? { cursor: body.cursor } : {}) } }))
    }
    if (method === 'POST' && path === '/api/data/query') {
      if (state.deny) return reply({ error: { code: 'forbidden', message: '关联查询权限已撤销' } }, 403)
      const query = request.postDataJSON() as QuerySpec; state.queries.push(query); return reply(resultFor(query))
    }
    if (method === 'POST' && path.startsWith('/api/data/query/ontology-sql')) {
      const body = request.postDataJSON() as OntologySQLRequest
      const response = { requestId: body.requestId, textHash: createHash('sha256').update(body.text).digest('hex') }
      if (path.endsWith('/complete')) return reply({ ...response, items: [] })
      if (path.endsWith('/format')) return reply({ ...response, text: body.text, diagnostics: [] })
      const query = queryFor(body)
      if (path.endsWith('/analyze')) {
        const parameters = Array.from(body.text.matchAll(/:([\p{L}\p{N}_]+)/gu), ([, name]) => ({ name, dataType: 'decimal', precision: 24, scale: 6, nullable: false, provided: body.parameters?.[name] !== undefined, ranges: [] }))
        return reply({ ...response, diagnostics: [], parameters, fields: resultFor(query).fields, scope: query.rows, ready: parameters.every((item) => item.provided), ...(parameters.every((item) => item.provided) ? { query } : {}) })
      }
      if (path.endsWith('/paths')) {
        const input = body as QueryPathsRequest; state.paths.push(input)
        const nodes = query.rows?.nodes ?? [{ id: 'n0', schemaId: query.from.schemaId!, alias: modelFor(query.from.schemaId!).name }]
        const from = nodes.find((node) => links.some((link) => link.sourceSchemaId === node.schemaId && link.targetSchemaId === input.targetSchemaId))!
        const link = links.find((item) => item.sourceSchemaId === from.schemaId && item.targetSchemaId === input.targetSchemaId)!
        const target = modelFor(input.targetSchemaId), alias = nodes.some((node) => node.alias === target.name) ? `${target.name}_2` : target.name
        const text = body.text.replace(/\n(WHERE|LIMIT)/, `\nJOIN LINK "${from.alias}" VIA "业务"."${link.name}" DIRECTION OUT AS "${alias}"\n$1`)
        return reply({ ...response, diagnostics: [], truncated: false, candidates: [{ id: 'path', fromAlias: from.alias, steps: [{ linkId: link.id, name: link.name, category: '业务', direction: 'out', fromAlias: from.alias, toAlias: alias, target }], text }] })
      }
      if (path === '/api/data/query/ontology-sql') { state.queries.push(query); return reply({ ...response, ...resultFor(query), query }) }
    }
    state.unexpected.push(`${method} ${path}`)
    return reply({ error: { code: 'unexpected_request', message: '隔离用例未定义此接口' } }, 404)
  })
  return state
}

for (const width of [1440, 390]) test(`实例详情在 ${width}px 下查看阶段计算并重试`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const state = await fixture(page, false, true)
  const base = '**/api/data/schemas/orders/instances/root'
  let status = 'failed'
  await page.route(base, (route) => route.fulfill({ json: { id: 'root', schemaId: 'orders', etag: 'instance', values: { amount: '10.00' } } }))
  await page.route(base + '/lifecycle?includeLinkEvents=true', (route) => route.fulfill({ json: {
    stageId: 'done', stages: [{ id: 'ready', name: '待办' }, { id: 'done', name: '完成' }],
    history: [{ id: 'run', name: '完成办理', from: 'ready', to: 'done', at: '2026-11-29T00:00:00Z',
      compute: { status, invocationId: 'run', ...(status === 'failed' ? { failureCode: 'python_error', retryAllowed: true } : {}) } },
    { id: 'created', eventType: 'record.lifecycle.created', from: '', to: 'ready', at: '2026-11-28T00:00:00Z' },
    { id: 'linked', eventType: 'record.lifecycle.link_created', from: 'done', to: 'done', at: '2026-11-28T00:00:00Z' },
    { id: 'removed', eventType: 'record.lifecycle.link_deleted', from: 'done', to: 'done', at: '2026-11-28T00:00:00Z' },
    { id: 'damaged', eventType: 'record.lifecycle.updated', from: 'done', to: 'done', at: '2026-11-28T00:00:00Z',
      compute: { status: 'failed', failureCode: 'invalid_lifecycle_event' } }],
  } }))
  await page.route(base + '/lifecycle/runs/run/retry-compute', (route) => {
    expect(route.request().method()).toBe('POST')
    expect(route.request().headers()['x-csrf-token']).toBe('fixture')
    status = 'succeeded'
    return route.fulfill({ status: 204 })
  })
  await page.route('**/api/execution/invocations/run', (route) => route.fulfill({ json: { id: 'run', status, output: { result: '完成计算' } } }))
  await page.goto('/#query')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByRole('checkbox', { name: '金额', exact: true }).check()
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    status = 'failed'
    await page.getByRole('button', { name: '查看', exact: true }).click()
    const dialog = page.getByRole('dialog', { name: '实例详情' })
    const retry = dialog.getByRole('button', { name: '重试计算' })
    await retry.focus()
    await expect(retry).toBeFocused()
    await expect(dialog.getByText(/阶段计算 失败.*Python 源码执行失败/)).toBeVisible()
    await expect(dialog.getByText(/流转事件损坏，无法重试/)).toBeVisible()
    await expect(dialog.getByText('创建记录 · 待办')).toBeVisible()
    await expect(dialog.getByText('更新记录 · 完成')).toBeVisible()
    await expect(dialog.getByText('建立关系 · 完成')).toBeVisible()
    await expect(dialog.getByText('移除关系 · 完成')).toBeVisible()
    await expect(retry).toHaveCount(1)
    await page.keyboard.press('Enter')
    await dialog.getByRole('button', { name: '查看结果' }).click()
    await expect(dialog.getByText(/完成计算/)).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
    await dialog.getByRole('button', { name: '关闭', exact: true }).last().click()
  }
  isolated(state)
})
for (const width of [1440, 390]) test(`实例详情在 ${width}px 下办理阶段审批`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const state = await fixture(page, false, true)
  const base = '**/api/data/schemas/orders/instances/root'
  let returned = false
  let notificationFailed = true
  let retries = 0
  await page.route(base, (route) => route.fulfill({ json: { id: 'root', schemaId: 'orders', etag: 'instance', values: { amount: '10.00' } } }))
  await page.route(base + '/lifecycle?includeLinkEvents=true', (route) => route.fulfill({ json: {
    stageId: returned ? 'draft' : 'review', stages: [{ id: 'draft', name: '草稿' }, { id: 'review', name: '审核中' }],
    available: [], approvals: returned ? [] : [{ id: 'task', canDecide: true }],
    history: [
      { id: 'submit', name: '提交审核', from: 'draft', to: 'review', at: '2026-11-29T00:00:00Z',
        ...(notificationFailed ? { notificationFailed: true, notificationFailureCode: 'delivery_failed', notificationRetryAllowed: true } : {}) },
      { id: 'previous', name: '上次退回', from: 'review', to: 'draft', at: '2026-11-28T00:00:00Z',
        notificationFailed: true, notificationFailureCode: 'authorization_changed' },
    ],
  } }))
  await page.route(base + '/lifecycle/runs/submit/retry-notification', (route) => {
    expect(route.request().method()).toBe('POST')
    expect(route.request().headers()['x-csrf-token']).toBe('fixture')
    expect(route.request().postData() ?? '').toBe('')
    retries++
    notificationFailed = false
    return route.fulfill({ status: 204 })
  })
  await page.route(base + '/approvals/task', (route) => {
    expect(route.request().method()).toBe('PUT')
    expect(route.request().postDataJSON()).toEqual({ decision: 'return', note: '补齐说明' })
    returned = true
    return route.fulfill({ status: 204 })
  })
  await page.goto('/#query')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByRole('checkbox', { name: '金额', exact: true }).check()
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '实例详情' })
  const sendBack = dialog.getByRole('button', { name: '退回', exact: true })
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    notificationFailed = true
    await page.getByRole('button', { name: '查看', exact: true }).click()
    await expect(sendBack).toBeDisabled()
    const retry = dialog.getByRole('button', { name: '重试通知', exact: true })
    const failed = dialog.getByText(/通知失败.*站内通知未送达/)
    await expect(failed).toBeVisible()
    await expect(retry).toHaveCount(1)
    await retry.scrollIntoViewIfNeeded()
    await retry.focus()
    await expect(retry).toBeFocused()
    expect(await dialog.evaluate(element => element.scrollWidth <= element.clientWidth + 1)).toBe(true)
    await page.keyboard.press('Enter')
    await expect(failed).toHaveCount(0)
    await expect(dialog.getByText(/通知失败.*投递期间权限发生变化/)).toBeVisible()
    await expect(retry).toHaveCount(0)
    await expect(dialog.getByText('阶段审批待办')).toBeVisible()
    await expect(dialog.getByText('审核中', { exact: true })).toBeVisible()
    const note = dialog.getByLabel('审批意见')
    await note.focus()
    await expect(note).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
    if (theme === '精密白') await dialog.getByRole('button', { name: '关闭', exact: true }).last().click()
  }
  expect(retries).toBe(2)
  await dialog.getByLabel('审批意见').fill('补齐说明')
  await sendBack.click()
  await expect(dialog.getByText('草稿', { exact: true })).toBeVisible()
  await expect(sendBack).toHaveCount(0)
  isolated(state)
})

async function addCustomer(page: Page, left = false) {
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByRole('checkbox', { name: '金额', exact: true }).check()
  await page.getByRole('button', { name: '添加关联', exact: true }).click()
  const target = page.getByRole('combobox', { name: '关联目标模型', exact: true })
  await expect(target.getByRole('option', { name: '业务 / 客户', exact: true })).toBeAttached()
  await target.selectOption('customers')
  await page.getByRole('button', { name: '查找关联路径', exact: true }).click()
  await page.getByRole('button', { name: left ? '保留无匹配的主对象 · 路径 1' : '采用关联路径 1', exact: true }).click()
  await expect(page.getByRole('checkbox', { name: '客户.名称', exact: true })).toBeVisible()
}

for (const width of [1440,390]) test(`多来源 CSV 在 ${width}px 选择第二个模型并顺序提交`, async ({page}) => {
  await page.setViewportSize({width,height:844})
  await fixture(page,false,false,true)
  await page.route('**/api/data/schemas/orders/write-capabilities', route => route.fulfill({json:{schemaId:'orders',operations:[{name:'create',allowed:true,writeFields:['*']}]}}))
  await page.route('**/api/data/csv-imports?schemaId=orders',route => route.fulfill({json:[]}))
  await page.route('**/api/data/csv-imports',route => route.fulfill({status:202,json:{status:'queued'}}))
  await page.goto('/#query')
  await page.getByRole('tab',{name:'可视化查询',exact:true}).click()
  for (const theme of ['深空蓝','精密白']) {
    await page.getByRole('group',{name:'界面主题'}).getByRole('button',{name:theme,exact:true}).click()
    await page.getByRole('button',{name:'CSV 导入任务'}).click()
    const dialog=page.getByRole('dialog',{name:'CSV 导入任务'})
    const add=dialog.getByRole('button',{name:'添加其他模型的 CSV'})
    await add.focus()
    await expect(add).toBeFocused()
    await page.keyboard.press('Enter')
    await dialog.getByLabel('目标模型').selectOption('customers')
    await dialog.getByLabel('CSV 文件',{exact:true}).setInputFiles({name:'orders.csv',mimeType:'text/csv',buffer:Buffer.from('金额\n9007199254740993.125\n')})
    const submit=dialog.getByRole('button',{name:'开始导入'})
    await expect(submit).toBeDisabled()
    await dialog.getByLabel('追加 CSV 文件').setInputFiles({name:'customers.csv',mimeType:'text/csv',buffer:Buffer.from('名称\n示例客户\n')})
    const sent=page.waitForRequest(req=>req.method()==='POST' && req.url().endsWith('/api/data/csv-imports'))
    await submit.click()
    expect((await sent).postDataJSON()).toMatchObject({schemaId:'orders',multiSource:true,chunks:[
      [{schemaId:'orders',values:{amount:'9007199254740993.125'}}],[{schemaId:'customers',values:{name:'示例客户'}}],
    ]})
    await expect(dialog.getByLabel('追加 CSV 文件')).toHaveCount(0)
    await page.keyboard.press('Escape')
  }
})

for (const width of [1440, 390]) test(`暂停的 CSV 在 ${width}px 切换未提交字段`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const state = await fixture(page, false, false, false, true)
  const base = '**/api/data/csv-imports'
  let changed = 0
  await page.route('**/api/data/schemas/orders/write-capabilities', route => route.fulfill({ json: {
    schemaId: 'orders', operations: [{ name: 'create', allowed: true, writeFields: ['*'] }],
  } }))
  await page.route(base + '?schemaId=orders', route => route.fulfill({ json: [{ id: 'job', schemaId: 'orders', status: 'paused', completedChunks: 1, totalChunks: 2, revision: changed, controlRevision: 1 + changed }] }))
  await page.route(base + '/job/field-binding', route => {
    expect(route.request().method()).toBe('PUT')
    expect(route.request().postDataJSON()).toEqual({ schemaId: 'orders', schemaEtag: 'orders', fromFieldId: 'amount', toFieldId: 'new-amount', revision: changed, controlRevision: 1 + changed })
    changed++
    return route.fulfill({ json: { status: 'paused' } })
  })
  await page.goto('/#query')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: 'CSV 导入任务' }).click()
    const dialog = page.getByRole('dialog', { name: 'CSV 导入任务' })
    await dialog.getByRole('button', { name: '切换导入字段' }).click()
    await dialog.getByLabel('来源字段').selectOption('amount')
    await dialog.getByLabel('目标字段').selectOption('new-amount')
    const apply = dialog.getByRole('button', { name: '确认切换字段' })
    await apply.focus()
    await expect(apply).toBeFocused()
    expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    await page.keyboard.press('Enter')
    await expect(apply).toHaveCount(0)
    await page.keyboard.press('Escape')
  }
  expect(changed).toBe(2)
  isolated(state)
})

for (const width of [1440, 390]) test(`映射 CSV 在 ${width}px 上传并等待取消回执`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const state = await fixture(page, false, false, true)
  let status = '', createAllowed = true, controlRevision = 0
  const base = '**/api/data/csv-imports'
  await page.route('**/api/data/schemas/orders/write-capabilities', (route) => route.fulfill({ json: {
    schemaId: 'orders', operations: [{ name: 'create', allowed: createAllowed, writeFields: ['*'] }],
  } }))
  const job = () => ({ id: 'import-job', schemaId: 'orders', status, completedChunks: 0, totalChunks: 1, controlRevision })
  await page.route(base + '?schemaId=orders', (route) => route.fulfill({ json: status ? [job()] : [] }))
  await page.route(base, (route) => {
    expect(route.request().method()).toBe('POST')
    expect(route.request().postDataJSON().chunks).toEqual([[{
      schemaId: 'orders', schemaEtag: 'orders', operation: 'create', clientKey: 'row-1', values: { amount: '123.456' },
    }]])
    status = 'queued'
    return route.fulfill({ status: 202, json: job() })
  })
  await page.route(base + '/import-job', (route) => {
    expect(route.request().method()).toBe('DELETE')
    status = 'canceling'
    return route.fulfill({ json: job() })
  })
  await page.route(base + '/import-job/pause', (route) => {
    const paused = status === 'queued'
    expect(route.request().method()).toBe('PUT')
    expect(route.request().postDataJSON()).toEqual({ paused, controlRevision })
    controlRevision++
    status = paused ? 'pausing' : 'queued'
    return route.fulfill({ json: job() })
  })
  await page.goto('/#query')
  const visual = page.getByRole('tab', { name: '可视化查询', exact: true })
  await visual.click()
  await expect(page.getByText('映射数据源', { exact: true })).toBeAttached()
  const open = page.getByRole('button', { name: 'CSV 导入任务' })
  const dialog = page.getByRole('dialog', { name: 'CSV 导入任务' })
  for (const theme of ['深空蓝', '精密白']) {
    status = ''
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await open.click()
    const start = dialog.getByRole('button', { name: '开始导入' })
    await expect(start).toBeDisabled()
    await dialog.getByLabel('CSV 文件').setInputFiles({ name: 'rows.csv', mimeType: 'text/csv', buffer: Buffer.from('金额\r\n123.456\r\n') })
    await start.focus()
    await expect(start).toBeFocused()
    await page.keyboard.press('Enter')
    const pause = dialog.getByRole('button', { name: '暂停导入' })
    await pause.focus()
    await expect(pause).toBeFocused()
    await page.keyboard.press('Enter')
    await expect(dialog.getByText(/暂停中，正在核对来源回执/)).toBeVisible()
    status = 'paused'
    await page.keyboard.press('Escape')
    await open.click()
    await expect(dialog.getByText(/已暂停.*0 \/ 1/)).toBeVisible()
    await dialog.getByRole('button', { name: '继续导入' }).click()
    await expect(pause).toBeVisible()
    await dialog.getByRole('button', { name: '取消任务' }).click()
    await dialog.getByRole('button', { name: '确认取消未提交块' }).click()
    await expect(dialog.getByText(/正在核对来源回执/)).toBeVisible()
    await expect(dialog.getByRole('button', { name: '取消任务' })).toHaveCount(0)
    status = 'canceled'
    await expect(dialog.getByText(/已取消.*0 \/ 1/)).toBeVisible()
    expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    await page.keyboard.press('Escape')
    await expect(dialog).toBeHidden()
  }
  createAllowed = false
  await page.reload()
  await visual.click()
  await open.click()
  await expect(dialog.getByText(/已取消/)).toBeVisible()
  await expect(dialog.getByLabel('CSV 文件')).toHaveCount(0)
  await page.route('**/api/data/capabilities', (route) => route.fulfill({ json: { backend: 'mysql', operations: ['query'] } }))
  await page.reload()
  await visual.click()
  await expect(page.getByText('映射数据源', { exact: true })).toBeAttached()
  await expect(open).toHaveCount(0)
  isolated(state)
})

for (const width of [1440, 390]) test(`CSV 导入任务在 ${width}px 重开后可修正失败块`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const state = await fixture(page)
  let status = 'failed'
  const tasks = '**/api/data/csv-imports'
  await page.route('**/api/data/schemas/orders/write-capabilities', (route) => route.fulfill({ json: {
    schemaId: 'orders', operations: [{ name: 'create', allowed: true, writeFields: ['*'] }],
  } }))
  await page.route(tasks + '?schemaId=orders', (route) => route.fulfill({ json: [
    { id: 'import-job', schemaId: 'orders', status, completedChunks: 1, totalChunks: 2,
      ...(status === 'failed' ? { error: { code: 'constraint_conflict', message: '记录冲突' } } : {}) },
  ] }))
  await page.route(tasks + '/import-job/failed-chunk', (route) => {
    if (route.request().method() === 'GET') return route.fulfill({ json: { schemaId: 'orders', schemaEtag: 'orders', revision: 1, clientKeys: ['row-101'] } })
    expect(route.request().postDataJSON()).toEqual({ revision: 1, chunk: [{
      schemaId: 'orders', schemaEtag: 'orders', clientKey: 'row-101', operation: 'create', values: { amount: '123.456' },
    }] })
    status = 'queued'
    return route.fulfill({ json: {} })
  })
  await page.goto('/#query')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  for (const theme of ['精密白', '深空蓝']) {
    status = 'failed'
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: 'CSV 导入任务' }).click()
    const dialog = page.getByRole('dialog', { name: 'CSV 导入任务' })
    const repair = dialog.getByRole('button', { name: '修正失败块' })
    await repair.focus()
    await expect(repair).toBeFocused()
    await page.keyboard.press('Enter')
    await expect(dialog.getByRole('radio', { name: '按记录键跳过' })).toHaveCount(0)
    await dialog.getByRole('region', { name: '修正失败块' }).getByLabel('CSV 文件').setInputFiles({ name: 'repair.csv', mimeType: 'text/csv', buffer: Buffer.from('金额\r\n123.456\r\n') })
    await dialog.getByRole('button', { name: '提交修正并继续' }).click()
    await expect(dialog.getByText(/处理中.*1 \/ 2/)).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
    await page.keyboard.press('Escape')
    await expect(dialog).toBeHidden()
  }
  isolated(state)
})

for (const width of [1440, 390]) test(`CSV 导入在 ${width}px 核对失败行并跳过`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const state = await fixture(page)
  const longKey = 'r'.repeat(128)
  const original = [...Array.from({ length: 99 }, (_, i) => `row-${i + 1}`), longKey]
  let revision = 4, done = false
  await page.route('**/api/data/schemas/orders/write-capabilities', (route) => route.fulfill({ json: {
    schemaId: 'orders', operations: [{ name: 'create', allowed: true, writeFields: ['*'] }],
  } }))
  await page.route('**/api/data/csv-imports?schemaId=orders', (route) => route.fulfill({ json: [{
    id: 'failed-job', schemaId: 'orders', status: done ? 'succeeded' : 'failed', completedChunks: done ? 2 : 1, totalChunks: 2,
    skippedRows: done ? 101 : revision === 4 ? 1 : 99, ...(done ? {} : { error: { code: 'constraint_conflict', message: '记录冲突' } }),
  }] }))
  await page.route('**/api/data/csv-imports/failed-job', (route) => route.fulfill({ json: {
    id: 'failed-job', skipped: [{ chunk: 1, clientKey: 'previous' }, ...original.map((clientKey) => ({ chunk: 2, clientKey }))],
  } }))
  await page.route('**/api/data/csv-imports/failed-job/failed-chunk', (route) => {
    const keys = revision === 4 ? original : [original[0], longKey]
    if (route.request().method() === 'GET') return route.fulfill({ json: {
      schemaId: 'orders', schemaEtag: 'orders', revision, clientKeys: keys, canSkipRows: true,
    } })
    if (revision === 4) {
      expect(route.request().postDataJSON()).toEqual({ revision: 4, skipClientKeys: [longKey] })
      revision++
      return route.fulfill({ status: 409, json: { error: { code: 'invalid_import_state', message: '修订号已过期' } } })
    }
    expect(route.request().postDataJSON()).toEqual({ revision: 5, skipClientKeys: keys })
    done = true
    return route.fulfill({ json: {} })
  })
  await page.goto('/#query')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  const open = page.getByRole('button', { name: 'CSV 导入任务', exact: true })
  const dialog = page.getByRole('dialog', { name: 'CSV 导入任务' })
  const selectRows = async () => {
    await dialog.getByRole('button', { name: '修正失败块' }).click()
    await dialog.getByRole('radio', { name: '按记录键跳过' }).check()
  }
  for (const theme of ['深空蓝', '精密白']) {
    revision = 4; done = false
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await open.click()
    await selectRows()
    const group = dialog.getByRole('group', { name: '选择要跳过的记录键' })
    const last = group.getByRole('checkbox', { name: longKey, exact: true })
    const submit = dialog.getByRole('button', { name: '跳过所选行并继续' })
    await expect(submit).toBeDisabled()
    await expect(group.getByRole('checkbox')).toHaveCount(100)
    await last.focus()
    await expect(last).toBeFocused()
    await page.keyboard.press('Space')
    await expect(last).toBeChecked()
    expect(await group.evaluate((el) => el.scrollHeight > el.clientHeight && el.scrollTop > 0 && el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    await submit.click()
    await expect(dialog.getByRole('alert')).toContainText('重新打开失败块')
    await selectRows()
    await expect(last).not.toBeChecked()
    await last.check()
    await group.getByRole('checkbox', { name: 'row-1', exact: true }).check()
    await expect(dialog.getByText(/本块全部记录/)).toBeVisible()
    await submit.click()
    await expect(dialog.getByText(/已完成.*2 \/ 2 块.*已跳过 101 行/)).toBeVisible()
    await page.keyboard.press('Escape')
    await open.click()
    await expect(dialog.getByText(/已跳过 101 行/)).toBeVisible()
    await dialog.getByRole('button', { name: '查看跳过记录' }).click()
    const history = dialog.getByRole('region', { name: '跳过记录' })
    await expect(history.getByText('previous', { exact: true })).toBeVisible()
    await history.getByLabel('原始块号').selectOption('2')
    await expect(history.getByRole('listitem')).toHaveCount(100)
    await expect(history.getByRole('listitem').last()).toHaveText(longKey)
    await dialog.getByRole('button', { name: '收起跳过记录' }).click()
    await expect(history).toBeHidden()
    await expect(dialog.getByRole('checkbox')).toHaveCount(0)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
    await page.keyboard.press('Escape')
  }
  isolated(state)
})
const isolated = (state: Awaited<ReturnType<typeof fixture>>) => { expect(state.errors).toEqual([]); expect(state.unexpected).toEqual([]) }
async function setSQL(page: Page, text: string) { await page.getByLabel('OntologySQL 编辑器', { exact: true }).click(); await page.keyboard.press('ControlOrMeta+A'); await page.keyboard.insertText(text) }
async function editorText(page: Page) { return (await page.getByLabel('OntologySQL 编辑器', { exact: true }).locator('.cm-line').allTextContents()).join('\n') }

test('从可视化创建左关联并保留 SQL 类型', async ({ page }) => {
  const state = await fixture(page)
  await page.goto('/#query')
  await addCustomer(page, true)
  await expect(page.getByRole('button', { name: '添加关联', exact: true })).toBeEnabled()
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  await expect.poll(() => state.queries[0]?.rows?.joins[0].type).toBe('left')
  await page.getByRole('tab', { name: 'OntologySQL', exact: true }).click()
  await expect.poll(() => editorText(page)).toContain('LEFT JOIN LINK')
  isolated(state)
})

for (const width of [1440, 390]) test(`可视化在 ${width}px 下追加第二跳左关联`, async ({ page }) => {
  const state = await fixture(page)
  await page.setViewportSize({ width, height: 844 })
  await page.goto('/#query')
  await addCustomer(page, true)
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    const button = page.getByRole('button', { name: '添加关联', exact: true })
    await button.focus()
    await expect(button).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  }
  await page.keyboard.press('Enter')
  await page.getByRole('combobox', { name: '关联目标模型', exact: true }).selectOption('teams')
  await page.getByRole('button', { name: '查找关联路径', exact: true }).click()
  await page.getByRole('button', { name: '保留无匹配的主对象 · 路径 1', exact: true }).click()
  await expect(page.getByRole('checkbox', { name: '团队.名称', exact: true })).toBeVisible()
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  await expect.poll(() => state.queries[0]?.rows?.joins.map((join) => join.type)).toEqual(['left', 'left'])
  isolated(state)
})

test('可视化配置左关联去重计数并续页与切换 SQL', async ({ page }) => {
  const state = await fixture(page)
  await page.goto('/#query')
  await addCustomer(page, true)
  await page.getByLabel('查询结果类型').selectOption('aggregate')
  await page.getByRole('checkbox', { name: '订单.金额', exact: true }).check()
  await page.getByLabel('指标1汇总方式').selectOption('countDistinct')
  await expect(page.getByRole('option', { name: '对象去重计数', exact: true })).toBeAttached()
  await expect(page.getByRole('option', { name: '路径计数', exact: true })).toBeAttached()
  await page.getByLabel('指标1计数对象').selectOption('n1')
  await expect(page.getByLabel('指标1显示名称')).toHaveValue('')
  await page.getByLabel('指标1显示名称').fill('客户数')
  await expect(page.getByLabel('排序字段')).toHaveCount(0)
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  await expect(page.getByRole('cell', { name: '7', exact: true })).toBeVisible()
  expect(state.queries[0].select).toEqual([])
  expect(state.queries[0].aggregate).toEqual({ groupBy: ['n0.amount'], measures: [{ id: 'm0', op: 'countDistinct', field: 'n1', name: '客户数' }] })
  await page.getByRole('button', { name: '下一页', exact: true }).click()
  await expect.poll(() => state.queries[1]?.page.cursor).toBe('aggregate-cursor')
  await page.getByRole('tab', { name: 'OntologySQL', exact: true }).click()
  await expect.poll(() => editorText(page)).toContain('COUNT(DISTINCT "客户") AS "客户数"')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await expect(page.getByLabel('指标1计数对象')).toHaveValue('n1')
  isolated(state)
})

for (const width of [1440, 390]) test(`关联行求和在 ${width}px 下可配置与运行`, async ({ page }) => {
  const state = await fixture(page)
  await page.setViewportSize({ width, height: 844 })
  await page.goto('/#query')
  await addCustomer(page, true)
  await page.getByLabel('查询结果类型').selectOption('aggregate')
  const operation = page.getByLabel('指标1汇总方式')
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await operation.focus()
    await expect(operation).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  }
  for (const op of ['sum', 'avg', 'min', 'max']) {
    await operation.selectOption(op)
    await page.getByLabel('指标1计算属性').selectOption('n0.amount')
    await page.getByRole('button', { name: '运行查询', exact: true }).click()
    await expect.poll(() => state.queries.at(-1)?.aggregate?.measures[0]).toEqual({ id: 'm0', op, field: 'n0.amount' })
  }
  isolated(state)
})

for (const width of [1440, 390]) test(`关联端条件在 ${width}px 下可配置、运行与保存`, async ({ page }) => {
  const state = await fixture(page, true)
  await page.setViewportSize({ width, height: 844 })
  await page.goto('/#query')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByRole('checkbox', { name: '金额', exact: true }).check()
  await page.getByLabel('关联筛选').selectOption('order-customer:out')
  const group = page.getByRole('group', { name: '关联端字段条件' })
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    const add = group.getByRole('button', { name: '添加条件', exact: true })
    await add.focus()
    await expect(add).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  }
  await page.keyboard.press('Enter')
  await group.getByLabel('比较值', { exact: true }).fill('示例记录')
  await group.getByRole('button', { name: '应用关联端条件' }).click()
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  await expect.poll(() => state.queries[0]?.relation?.where?.args?.[0]).toEqual({ op: 'eq', field: 'name', value: '示例记录' })
  await page.getByRole('button', { name: '保存当前查询', exact: true }).click()
  await page.getByRole('dialog').getByRole('textbox').fill('关联条件模板')
  await page.getByRole('dialog').getByRole('button', { name: '确认保存', exact: true }).click()
  await expect.poll(() => state.creates[0]?.query.relation?.where?.args?.[0]).toEqual({ op: 'eq', field: 'name', parameter: '条件1' })
  expect(JSON.stringify(state.creates[0])).not.toContain('示例记录')
})

test('单跳无关联筛选保存并在可视化和 SQL 间往返', async ({ page }) => {
  const state = await fixture(page, true)
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/#query')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByRole('checkbox', { name: '金额', exact: true }).check()
  await page.getByLabel('关联筛选').selectOption('order-customer:out')
  await page.getByLabel('匹配方式').selectOption('not_exists')
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  const relation = { linkId: 'order-customer', direction: 'out', operator: 'not_exists' }
  await expect.poll(() => state.queries[0]?.relation).toEqual(relation)
  await page.getByRole('tab', { name: 'OntologySQL', exact: true }).click()
  await expect.poll(() => editorText(page)).toContain('NOT EXISTS (SELECT 1 FROM LINK "订单"."客户")')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await expect(page.getByLabel('关联筛选')).toHaveValue('order-customer:out')
  await expect(page.getByLabel('匹配方式')).toHaveValue('not_exists')
  await page.getByRole('button', { name: '保存当前查询', exact: true }).click()
  await page.getByRole('dialog').getByRole('textbox').fill('未关联客户')
  await page.getByRole('dialog').getByRole('button', { name: '确认保存', exact: true }).click()
  await expect.poll(() => state.creates[0]?.query.relation).toEqual(relation)
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
  expect(state.errors).toEqual([])
  expect(state.unexpected).toEqual([])
})

for (const width of [1440, 390]) {
  test(`关联查询保存不含实参，按行展示和续页，撤权清除 ${width}px`, async ({ page }) => {
    const state = await fixture(page); await page.setViewportSize({ width, height: 1000 }); await page.goto('/#query'); await addCustomer(page)
    await page.getByRole('checkbox', { name: '客户.名称', exact: true }).check()
    await page.getByRole('button', { name: '添加条件', exact: true }).click()
    await page.getByRole('combobox', { name: '筛选字段', exact: true }).selectOption('n0.amount')
    await page.getByRole('combobox', { name: '筛选运算符', exact: true }).selectOption('gte')
    await page.getByLabel('比较值', { exact: true }).fill('123456789012345678.000001')
    await page.getByRole('button', { name: '保存当前查询', exact: true }).click()
    await page.getByRole('dialog').getByRole('textbox', { name: '查询名称', exact: true }).fill('订单客户关联')
    await page.getByRole('dialog').getByRole('button', { name: '确认保存', exact: true }).click()
    const runner = page.getByRole('region', { name: '已保存查询', exact: true })
    await expect(runner).toBeVisible(); expect(state.executes).toHaveLength(0); expect(state.queries).toHaveLength(0)
    expect(JSON.stringify(state.creates[0])).not.toContain('123456789012345678')
    expect(state.creates[0].query.rows?.joins[0].linkId).toBe('order-customer')
    expect(state.creates[0].query.where?.args?.[0]).toEqual({ op: 'gte', field: 'n0.amount', parameter: '条件1' })
    await runner.getByRole('combobox', { name: '条件1参数方式', exact: true }).selectOption('value')
    await runner.locator('#saved-条件1').fill('1.000001')
    await runner.getByRole('button', { name: '运行保存查询', exact: true }).click()
    await expect(runner.getByRole('table', { name: '关联行查询结果', exact: true }).locator('tbody tr')).toHaveCount(2)
    await runner.getByText('查看来源', { exact: true }).first().click(); await expect(runner.getByText('same-root', { exact: true }).first()).toBeVisible()
    await runner.getByRole('button', { name: '保存查询下一页', exact: true }).click()
    await expect.poll(() => state.executes.length).toBe(2)
    expect(state.executes[1]).toEqual({ parameters: { 条件1: '1.000001' }, cursor: 'row-cursor' })
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    state.deny = true; await runner.getByRole('button', { name: '运行保存查询', exact: true }).click()
    await expect(runner).toHaveCount(0); await expect(page.getByRole('table')).toHaveCount(0)
    isolated(state)
  })
}

test('从空白可视化添加两条Link，按角色筛选，精确数值与绑定在两种模式间完整保留', async ({ page }) => {
  const state = await fixture(page); await page.goto('/#query'); await addCustomer(page)
  expect(state.queries).toEqual([])
  await page.getByRole('checkbox', { name: '客户.名称', exact: true }).check()
  await page.getByRole('button', { name: '添加关联', exact: true }).click()
  const target = page.getByRole('combobox', { name: '关联目标模型', exact: true })
  await expect(target.getByRole('option', { name: '业务 / 团队', exact: true })).toBeAttached(); await target.selectOption('teams')
  await page.getByRole('button', { name: '查找关联路径', exact: true }).click(); await page.getByRole('button', { name: '采用关联路径 1', exact: true }).click()
  await page.getByRole('checkbox', { name: '团队.名称', exact: true }).check()
  await page.getByRole('button', { name: '添加条件', exact: true }).click()
  await page.getByRole('combobox', { name: '筛选字段', exact: true }).selectOption('n0.amount')
  await page.getByRole('combobox', { name: '筛选运算符', exact: true }).selectOption('gte')
  await page.getByLabel('比较值', { exact: true }).fill('9007199254740993.000001')
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  await expect(page.getByRole('table', { name: '关联行查询结果', exact: true }).locator('tbody tr')).toHaveCount(2)
  const query = state.queries[0]; expect(query.rows?.joins).toHaveLength(2); expect(query.where?.args?.[0].value).toBe('9007199254740993.000001')
  await page.getByRole('button', { name: '下一页', exact: true }).click(); await expect.poll(() => state.queries.length).toBe(2)
  expect(state.queries[1]).toEqual({ ...query, page: { limit: 25, cursor: 'row-cursor' } })
  await page.getByRole('tab', { name: 'OntologySQL', exact: true }).click()
  await expect.poll(() => editorText(page)).toContain('JOIN LINK "客户" VIA "业务"."客户团队" DIRECTION OUT AS "团队"')
  await expect(page.locator('#parameter-条件1')).toHaveValue('9007199254740993.000001')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await expect(page.getByLabel('比较值', { exact: true })).toHaveValue('9007199254740993.000001')
  await expect(page.getByRole('checkbox', { name: '团队.名称', exact: true })).toBeChecked()
  expect(state.queries).toHaveLength(2); isolated(state)
})

test('反向自关联保留两个角色，改名不改变字段身份，403清除关联结果', async ({ page }) => {
  const state = await fixture(page); await page.goto('/#query')
  await setSQL(page, 'SELECT "本人"."名称", "下级"."名称"\nFROM "业务"."客户" AS "本人"\nJOIN LINK "本人" VIA "业务"."上级客户" DIRECTION IN AS "下级"\nLIMIT 25;')
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await expect(page.getByRole('checkbox', { name: '下级.名称', exact: true })).toBeChecked()
  await page.getByLabel('模型角色 2', { exact: true }).fill('直属下级')
  await page.getByRole('button', { name: '运行查询', exact: true }).click(); await expect.poll(() => state.queries.length).toBe(1)
  expect(state.queries[0].rows?.joins[0].direction).toBe('in'); expect(state.queries[0].select).toEqual(['n0.name', 'n1.name'])
  state.deny = true; await page.getByRole('button', { name: '运行查询', exact: true }).click()
  await expect(page.getByRole('alert')).toContainText('关联查询权限已撤销')
  await expect(page.getByRole('table')).toHaveCount(0); await expect(page.getByRole('checkbox', { name: '直属下级.名称', exact: true })).toHaveCount(0)
  isolated(state)
})

test('390px下关联配置和结果无横向溢出，移除关联前确认结果粒度', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 }); const state = await fixture(page); await page.goto('/#query'); await addCustomer(page)
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await page.getByRole('button', { name: '运行查询', exact: true }).click(); await expect(page.getByRole('table', { name: '关联行查询结果', exact: true })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await page.getByRole('button', { name: '移除最后一个关联', exact: true }).click()
  await expect(page.getByText(/移除后返回单模型对象列表/)).toBeVisible()
  await page.getByRole('button', { name: '确认移除关联', exact: true }).click()
  await expect(page.getByRole('checkbox', { name: '金额', exact: true })).toBeChecked()
  await expect(page.getByRole('button', { name: '下一页', exact: true })).toBeDisabled()
  isolated(state)
})

test('四条Link的SQL完整转换，达到预算后停用添加关联', async ({ page }) => {
  const state = await fixture(page); await page.goto('/#query')
  const sql = 'SELECT "角色0"."名称", "角色4"."名称"\nFROM "业务"."客户" AS "角色0"\n' + [0, 1, 2, 3].map((index) => `JOIN LINK "角色${index}" VIA "业务"."上级客户" DIRECTION OUT AS "角色${index + 1}"`).join('\n') + '\nLIMIT 25;'
  await setSQL(page, sql); await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await expect(page.getByLabel('模型角色 5', { exact: true })).toHaveValue('角色4')
  await expect(page.getByRole('button', { name: '添加关联', exact: true })).toBeDisabled()
  await page.getByRole('tab', { name: 'OntologySQL', exact: true }).click(); await expect.poll(() => editorText(page)).toBe(sql)
  isolated(state)
})

test('切换SQL时元数据授权拒绝会清除可视化旧结果与字段候选', async ({ page }) => {
  const state = await fixture(page); await page.goto('/#query'); await addCustomer(page)
  await page.getByRole('button', { name: '运行查询', exact: true }).click()
  await expect(page.getByRole('table', { name: '关联行查询结果', exact: true })).toBeVisible()
  state.denyContext = true
  await page.getByRole('tab', { name: 'OntologySQL', exact: true }).click()
  await expect(page.getByRole('button', { name: '重新读取查询权限', exact: true })).toBeVisible()
  await expect(page.getByRole('table')).toHaveCount(0)
  await expect(page.getByRole('checkbox', { name: '客户.名称', exact: true })).toHaveCount(0)
  await expect(page.getByRole('tab', { name: '可视化查询', exact: true })).toHaveAttribute('aria-selected', 'true')
  isolated(state)
})
