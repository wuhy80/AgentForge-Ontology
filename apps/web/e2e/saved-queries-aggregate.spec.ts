import { createHash } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import type { DefinitionRecord, QueryContextModel, QuerySpec, SavedQuery, SavedQueryInput, SavedQueryTemplate } from '../src/lib/types';

const sqliteGroupedSQL = [
  'SELECT "订单"."状态", SUM("订单"."金额") AS "金额合计"',
  'FROM "业务"."订单" AS "订单"',
  'GROUP BY "订单"."状态"',
  'LIMIT 25;',
];
const sqliteTotalSQL = ['SELECT SUM("订单"."金额") AS "金额合计"', 'FROM "业务"."订单" AS "订单"', 'LIMIT 25;'];

// Browser verification uses only in-memory HTTP fixtures, never business data.
async function fixture(page: Page, sqlite = false) {
  const tenantId = 'saved-query-browser';
  const model: QueryContextModel = { schemaId: 'orders', categoryId: 'business', category: '业务', name: '订单', fields: [{ id: 'state', name: '状态', dataType: 'string', filterable: true, sortable: true }, { id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 6, filterable: true, sortable: true }] };
  const schema: DefinitionRecord = { status: 'active', etag: 'current', definition: { id: model.schemaId, tenantId, categoryId: 'business', groupId: 'group', kind: 'schema', name: model.name, schema: { mode: 'schema_2_db', storageLayout: 'single', properties: model.fields } } };
  if (sqlite) {
    const definition = schema.definition.schema!;
    definition.mode = 'db_2_schema';
    definition.storageBinding = { dataSourceId: 'sqlite:orders', table: 'orders', namespace: 'main', idColumn: 'id' };
    definition.properties = model.fields.map(field => ({ ...field, dataType: 'int64', mapping: { dataSourceId: 'sqlite:orders', table: 'orders', namespace: 'main', column: field.id } }));
    model.fields = model.fields.map(field => ({ ...field, dataType: 'int64' }));
  }
  const template: SavedQueryTemplate = { query: { from: { schemaId: model.schemaId }, select: ['amount'], where: { op: 'gte', field: 'amount', parameter: '最低金额' }, page: { limit: 25 } }, parameters: [{ name: '最低金额', dataType: 'decimal', precision: 24, scale: 6, nullable: false }] };
  const records = new Map<string, SavedQuery>();
  const state = { creates: [] as SavedQueryInput[], compiles: [] as unknown[], executes: [] as { id: string; body: { parameters: Record<string, unknown> } }[], queries: [] as QuerySpec[], unexpected: [] as string[], errors: [] as string[], writes: [] as { method: string; ifMatch: string | undefined }[] };
  page.on('pageerror', (error) => state.errors.push(error.message));
  await page.route('**/api/**', async (route) => {
    const request = route.request(), url = new URL(request.url()), path = url.pathname, method = request.method();
    const reply = (json: unknown, status = 200) => route.fulfill({ json, status });
    if (path === '/api/metadata/auth/session') return reply({ user: { id: 'reader', tenantId, username: 'reader', displayName: '查询用户', administrator: false, enabled: true, roleIds: [], etag: 'user' }, csrfToken: 'fixture', expiresAt: Math.floor(Date.now() / 1000) + 3600 });
    if (path === '/api/metadata/capabilities') return reply({ definitions: ['schema'], lifecycle: ['draft', 'active'], schemaModes: ['schema_2_db'], storageLayouts: ['single'] });
    if (path === '/api/data/capabilities') return reply({ backend: 'mysql', operations: ['query'], maxPageSize: 100, maxSortFields: 1, savedQueries: true, aggregates: true, aggregateMappedDrivers: sqlite ? ['sqlite'] : [], maxAggregateGroups: 1000, maxAggregateGroupFields: 3, maxAggregateMeasures: 20 });
    if (path === '/api/execution/capabilities') return reply({ invocation: true, runtimes: ['python'] });
    if (path === '/api/data/sources' || path === '/api/metadata/auth/connections') return reply({ data: [], hasMore: false });
    if (path === '/api/metadata/categories') return reply({ data: [{ id: 'business', tenantId, name: '业务' }], hasMore: false });
    if (path === '/api/metadata/groups') return reply({ data: [{ id: 'group', tenantId, categoryId: 'business', name: '基础模型' }], hasMore: false });
    if (path === '/api/metadata/definitions') return reply({ data: url.searchParams.get('view') === 'draft' ? [] : [schema], hasMore: false });
    if (path === '/api/data/query/context') return reply({ models: [model] });
    if (path === '/api/data/schemas/orders/write-capabilities') return reply({ schemaId: 'orders', operations: [] });
    if (path === '/api/metadata/schemas/orders/links') return reply({ data: [] });
    const result = (query: QuerySpec) => sqlite && query.aggregate ? { data: [], fields: [model.fields[0], { id: 'm0', name: '金额合计', dataType: 'decimal', precision: 65, scale: 0 }], aggregateMode: true, aggregateRows: [{ values: { state: '1', m0: '18446744073709551613' } }], hasMore: false } : query.aggregate ? { data: [], fields: [model.fields[0], { id: query.aggregate.measures[0].id, name: '金额合计', dataType: 'decimal', precision: 65, scale: 6 }], aggregateMode: true, aggregateRows: [{ values: { state: 'READY', [query.aggregate.measures[0].id]: '9007199254740993.000001' } }], hasMore: false } : { data: [{ id: 'row', schemaId: model.schemaId, etag: 'row', values: { amount: '9007199254740993.000001' } }], fields: [model.fields[1]], hasMore: false };
    if (path === '/api/data/query' && method === 'POST') { const query = request.postDataJSON() as QuerySpec; state.queries.push(query); return reply(result(query)); }
    if (path === '/api/data/query/ontology-sql/analyze') {
      const body = request.postDataJSON();
      const grouped = body.text === sqliteGroupedSQL.join('\n');
      if (sqlite && state.queries[0]?.aggregate && (grouped || body.text === sqliteTotalSQL.join('\n'))) {
        const query = grouped ? state.queries[0] : { ...state.queries[0], aggregate: { ...state.queries[0].aggregate, groupBy: [] } };
        const fields = result(query).fields;
        return reply({ requestId: body.requestId, textHash: createHash('sha256').update(body.text).digest('hex'), diagnostics: [], parameters: [], fields: grouped ? fields : fields.slice(1), ready: true, query });
      }
      return reply({ requestId: body.requestId, textHash: createHash('sha256').update(body.text).digest('hex'), diagnostics: [], parameters: [{ ...template.parameters[0], ranges: [], provided: !!body.parameters?.最低金额 }], fields: [model.fields[1]], ready: !!body.parameters?.最低金额, query: { ...template.query, where: { op: 'gte', field: 'amount', value: body.parameters?.最低金额 ?? '0' } } });
    }
    if (path === '/api/data/query/ontology-sql/complete') { const body = request.postDataJSON(); return reply({ requestId: body.requestId, textHash: createHash('sha256').update(body.text).digest('hex'), items: [] }); }
    if (path === '/api/data/saved-queries/compile') { state.compiles.push(request.postDataJSON()); return reply(template); }
    if (path === '/api/data/saved-queries') {
      if (method === 'GET') return reply({ data: [...records.values()].map(({ id, name, etag, createdAt, updatedAt }) => ({ id, name, etag, createdAt, updatedAt })), hasMore: false });
      const body = request.postDataJSON() as SavedQueryInput; state.creates.push(body);
      const saved = { ...body, id: `saved-${state.creates.length}`, etag: 'created', createdAt: '2026-11-08T00:00:00Z', updatedAt: '2026-11-08T00:00:00Z' };
      records.set(saved.id, saved); return reply(saved, 201);
    }
    const saved = path.match(/^\/api\/data\/saved-queries\/([^/]+)(\/execute)?$/);
    if (saved) {
      const record = records.get(saved[1]);
      if (!record) return reply({ code: 'not_found', message: '查询不存在' }, 404);
      if (saved[2]) { const body = request.postDataJSON(); state.executes.push({ id: saved[1], body }); return reply(result(record.query)); }
      if (method === 'GET') return reply(record);
      state.writes.push({ method, ifMatch: request.headers()['if-match'] });
      if (method === 'DELETE') { records.delete(record.id); return route.fulfill({ status: 204 }); }
      const updated = { ...record, ...request.postDataJSON(), etag: 'updated' }; records.set(record.id, updated); return reply(updated);
    }
    state.unexpected.push(`${method} ${path}`); return reply({ code: 'fixture_unhandled', message: '隔离测试未定义此接口' }, 404);
  });
  return state;
}

for (const width of [1440, 390]) test(`按引用字段筛选个人查询（${width}px）`, async ({ page }) => {
  await fixture(page);
  await page.setViewportSize({ width, height: 900 });
  await page.route('**/api/data/capabilities', route => route.fulfill({ json: {
    backend: 'mysql', operations: ['query'], savedQueries: true, savedQueryFieldFilter: true, savedQueryBatchReplacement: true,
  } }));
  const record = (id: string, name: string) => ({ id, name, etag: id, createdAt: '', updatedAt: '' });
  await page.route('**/api/data/saved-queries?*', route => {
    const params = new URL(route.request().url()).searchParams;
    if (params.has('fieldId')) expect(params.get('definitionId')).toBe('orders');
    const data = params.get('fieldId') === 'state' ? [] : [
      record('first', '金额模板'), ...(!params.has('fieldId') ? [record('second', '其他模板')] : []),
    ];
    return route.fulfill({ json: { data, hasMore: false } });
  });
  await page.goto('/#query');
  await page.getByRole('button', { name: '我的查询', exact: true }).click();
  const field = page.getByRole('combobox', { name: '引用字段' });
  await page.getByRole('combobox', { name: '引用模型' }).selectOption('orders');
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click();
    await page.getByRole('checkbox', { name: '选中查询 其他模板' }).check();
    await field.focus();
    await expect(field).toBeFocused();
    await field.selectOption('amount');
    await expect(page.getByRole('button', { name: '金额模板', exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: '其他模板', exact: true })).toHaveCount(0);
    await expect(page.getByRole('button', { name: /批量切换字段/ })).toHaveCount(0);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
    await field.selectOption('state');
    await expect(page.getByText('没有引用此字段的保存查询。')).toBeVisible();
    await field.selectOption('');
  }
});

for (const width of [1440, 390]) test(`批量切换字段在 ${width}px 下先预览后确认`, async ({ page }) => {
  await fixture(page);
  await page.setViewportSize({ width, height: 900 });
  const saved = (id: string, name: string): SavedQuery => ({
    id, name, etag: id, createdAt: '', updatedAt: '', source: { kind: 'visual' }, parameters: [],
    query: { from: { schemaId: 'orders' }, select: ['old'], page: { limit: 10 } },
  });
  const records = [saved('first', '模板甲'), saved('second', '模板乙')];
  await page.route('**/api/data/capabilities', route => route.fulfill({ json: {
    backend: 'mysql', operations: ['query'], savedQueries: true, savedQueryBatchReplacement: true,
  } }));
  await page.route('**/api/data/saved-queries?*', route => route.fulfill({ json: { data: records, hasMore: false } }));
  await page.route('**/api/data/saved-queries/first', route => route.fulfill({ json: records[0] }));
  await page.route('**/api/data/query/context?*', route => route.fulfill({ json: { models: [{
    schemaId: 'orders', fields: ['old', 'new'].map((id) => ({ id, name: id, dataType: 'int64' })),
  }] } }));
  const calls: boolean[] = [];
  await page.route(/\/api\/data\/saved-queries\/replace-fields(?:\/preview)?$/, route => {
    calls.push(route.request().url().endsWith('/preview'));
    expect(route.request().postDataJSON()).toEqual({ schemaId: 'orders', fromFieldId: 'old', toFieldId: 'new',
      items: [{ id: 'first', etag: 'first' }, { id: 'second', etag: 'second' }] });
    return route.fulfill({ json: { data: records, hasMore: false } });
  });
  await page.goto('/#query');
  await page.getByRole('button', { name: '我的查询', exact: true }).click();
  await page.getByRole('checkbox', { name: '选中查询 模板甲' }).check();
  await page.getByRole('checkbox', { name: '选中查询 模板乙' }).check();
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click();
    await page.getByRole('button', { name: '批量切换字段（2）' }).click();
    const dialog = page.getByRole('dialog', { name: '批量切换查询字段' });
    const original = dialog.getByRole('combobox', { name: '原字段', exact: true });
    await expect(original).toBeEnabled();
    await original.focus();
    await expect(original).toBeFocused();
    await original.selectOption('old');
    await dialog.getByRole('combobox', { name: '目标字段', exact: true }).selectOption('new');
    await dialog.getByRole('button', { name: '预览切换' }).click();
    await expect(dialog.getByText(/所选模板中/)).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
    await dialog.getByRole('button', { name: theme === '精密白' ? '取消' : '确认切换' }).click();
    await expect(dialog).toHaveCount(0);
  }
  expect(calls).toEqual([true, true, false]);
});

for (const width of [1440, 390]) test(`保存查询在 ${width}px 下预览与切换字段`, async ({ page }) => {
  await fixture(page);
  await page.setViewportSize({ width, height: 900 });
  const saved: SavedQuery = { id: 'replace', name: '订单金额', etag: 'old', createdAt: '', updatedAt: '',
    source: { kind: 'ontology-sql', text: 'SELECT "旧金额"' }, query: { from: { schemaId: 'orders' },
      rows: { nodes: [{ id: 'n0', schemaId: 'orders', alias: '订单' }, { id: 'n1', schemaId: 'orders', alias: '关联订单' }],
        joins: [{ from: 'n0', to: 'n1', linkId: 'related', direction: 'out' }] },
      select: ['n0.old-amount', 'n1.old-amount'], page: { limit: 10 } }, parameters: [] };
  let confirmed = false;
  await page.route('**/api/data/capabilities', route => route.fulfill({ json: {
    backend: 'mysql', operations: ['query'], savedQueries: true, savedQueryFieldReplacement: true,
  } }));
  await page.route('**/api/data/saved-queries?*', route => route.fulfill({ json: { data: [saved], hasMore: false } }));
  await page.route('**/api/data/query/context?*', route => route.fulfill({ json: { models: [{
    schemaId: 'orders', categoryId: 'business', category: '业务', name: '订单',
    fields: [{ id: 'old-amount', name: '旧金额', dataType: 'decimal', precision: 24, scale: 6, filterable: true, sortable: true },
      { id: 'new-amount', name: '新金额', dataType: 'decimal', precision: 24, scale: 6, filterable: true, sortable: true }],
  }] } }));
  const preview = { name: saved.name, source: { kind: 'visual' }, query: { ...saved.query, select: ['n0.old-amount', 'n1.new-amount'] }, parameters: [] };
  await page.route('**/api/data/saved-queries/replace/replace-field-preview', route => {
    expect(confirmed).toBe(false);
    expect(route.request().headers()['if-match']).toBe('"old"');
    expect(route.request().postDataJSON()).toEqual({ fromFieldId: 'old-amount', toFieldId: 'new-amount', nodeId: 'n1' });
    return route.fulfill({ json: preview });
  });
  await page.route('**/api/data/saved-queries/replace', route => {
    if (route.request().method() === 'GET') return route.fulfill({ json: saved });
    expect(route.request().headers()['if-match']).toBe('"old"');
    expect(route.request().postDataJSON()).toEqual(preview);
    confirmed = true;
    return route.fulfill({ json: { ...saved, ...preview, etag: 'new' } });
  });
  await page.goto('/#query');
  await page.getByRole('button', { name: '我的查询', exact: true }).click();
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click();
    await page.getByRole('button', { name: '切换字段 订单金额', exact: true }).click();
    const dialog = page.getByRole('dialog', { name: '切换查询字段' });
    const from = dialog.getByRole('combobox', { name: '原字段', exact: true });
    await expect(from).toBeEnabled();
    await dialog.getByRole('combobox', { name: '关联角色', exact: true }).selectOption('n1');
    await from.focus();
    await expect(from).toBeFocused();
    await from.selectOption('old-amount');
    await dialog.getByRole('combobox', { name: '目标字段', exact: true }).selectOption('new-amount');
    await dialog.getByRole('button', { name: '预览切换' }).click();
    await expect(dialog.getByText(/引用将改为/)).toBeVisible();
    expect(confirmed).toBe(false);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
    await dialog.getByRole('button', { name: theme === '精密白' ? '取消' : '确认切换' }).click();
    await expect(dialog).toHaveCount(0);
  }
  expect(confirmed).toBe(true);
});

for (const width of [1440, 390]) test(`团队模板共享与撤回 ${width}px`, async ({ page }) => {
  await fixture(page);
  await page.setViewportSize({ width, height: 900 });
  let groupId = '';
  let etag = 'initial';
  await page.route('**/api/data/capabilities', route => route.fulfill({ json: {
    backend: 'mysql', operations: ['query'], maxPageSize: 100, maxSortFields: 1, savedQueries: true, savedQuerySharing: true,
  } }));
  await page.route('**/api/metadata/auth/session', route => route.fulfill({ json: {
    user: { id: 'reader', tenantId: 'saved-query-browser', username: 'reader', displayName: '查询用户', administrator: false, enabled: true, roleIds: [], etag: 'user', sessionGroups: [{ id: 'review', name: '复核组' }] },
    csrfToken: 'fixture', expiresAt: Math.floor(Date.now() / 1000) + 3600,
  } }));
  await page.route('**/api/data/saved-queries?*', route => {
    const shared = new URL(route.request().url()).searchParams.get('scope') === 'shared';
    return route.fulfill({ json: { data: [{ id: shared ? 'other' : 'owner', name: shared ? '共享订单' : '我的订单', etag, groupId, shared }], hasMore: false } });
  });
  await page.route('**/api/data/saved-queries/owner/sharing', route => {
    expect(route.request().headers()['if-match']).toBe(`"${etag}"`);
    groupId = route.request().postDataJSON().groupId;
    etag = 'updated';
    return route.fulfill({ status: 204 });
  });
  await page.goto('/#query');
  await page.getByRole('button', { name: '我的查询', exact: true }).click();
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click();
    await page.getByRole('button', { name: '共享查询 我的订单' }).click();
    const picker = page.getByRole('dialog', { name: '共享查询' }).getByLabel('用户组');
    await picker.focus();
    await expect(picker).toBeFocused();
    await picker.selectOption(theme === '精密白' ? 'review' : '');
    await page.getByRole('button', { name: '保存共享设置' }).click();
    await expect(picker).toHaveCount(0);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
  }
  expect(groupId).toBe('');
  await page.getByRole('button', { name: '共享给我的' }).click();
  await expect(page.getByRole('button', { name: '共享订单', exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: /重命名查询/ })).toHaveCount(0);
});

for (const width of [1440, 390]) {
  test(`共享查询计划预览与撤权（${width}px）`, async ({ page }) => {
    const state = await fixture(page);
    const query: QuerySpec = {
      from: { schemaId: 'orders' }, select: ['amount'],
      where: { op: 'gte', field: 'amount', parameter: '金额下限' }, page: { limit: 25 },
    };
    const parameters = [{ name: '金额下限', dataType: 'decimal', precision: 24, scale: 6, nullable: false }];
    let revoked = false;
    let reads = 0;
    await page.route('**/api/data/capabilities', route => route.fulfill({ json: { backend: 'mysql', operations: ['query'], savedQueries: true, savedQuerySharing: true } }));
    await page.route('**/api/data/saved-queries?*', route => route.fulfill({ json: {
      data: new URL(route.request().url()).searchParams.get('scope') === 'shared' ? [{ id: 'team', name: '复核订单', shared: true }] : [], hasMore: false,
    } }));
    await page.route('**/api/data/saved-queries/team', route => {
      expect(route.request().method()).toBe('GET');
      reads++;
      return revoked ? route.fulfill({ status: 403, json: { code: 'forbidden', message: '共享已撤回' } })
        : route.fulfill({ json: { id: 'team', name: '复核订单', shared: true, query, parameters, source: { kind: 'visual' } } });
    });
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/#query');
    await page.getByRole('button', { name: '我的查询', exact: true }).click();
    await page.getByRole('button', { name: '共享给我的' }).click();
    const preview = page.getByRole('button', { name: '预览计划 复核订单' });
    for (const theme of ['精密白', '深空蓝']) {
      await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click();
      await preview.focus();
      await preview.press('Enter');
      const dialog = page.getByRole('dialog', { name: '查询计划' });
      await expect(dialog.getByText('amount 大于或等于 参数「金额下限」')).toBeVisible();
      const details = dialog.getByText('完整计划 JSON');
      await details.focus();
      await details.press('Enter');
      await expect(dialog.locator('pre')).toBeVisible();
      expect(JSON.parse(await dialog.locator('pre').innerText())).toEqual({ query, parameters });
      expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true);
      await page.keyboard.press('Escape');
      await expect(preview).toBeFocused();
    }
    revoked = true;
    await preview.click();
    await expect(page.getByText('共享已撤回').first()).toBeVisible();
    await expect(page.getByRole('dialog', { name: '查询计划' })).toHaveCount(0);
    expect(reads).toBe(3);
    expect(state.executes).toHaveLength(0);
  });

  test(`SQL保存不含实参，加载不执行，显式运行、改名与删除 ${width}px`, async ({ page }) => {
    const state = await fixture(page); await page.setViewportSize({ width, height: 1000 }); await page.goto('/#query');
    const editor = page.getByLabel('OntologySQL 编辑器', { exact: true });
    await editor.click(); await page.keyboard.insertText('SELECT "金额" FROM "订单" WHERE "金额" >= :最低金额 LIMIT 25;');
    await page.getByRole('combobox', { name: '最低金额赋值方式' }).selectOption('value');
    await page.locator('input[id="parameter-最低金额"]').fill('123456789012345678.000001');
    await page.getByRole('button', { name: '保存当前查询', exact: true }).click();
    const dialog = page.getByRole('dialog', { name: '保存查询', exact: true });
    await dialog.getByRole('textbox', { name: '查询名称', exact: true }).fill('金额筛选');
    await dialog.getByRole('button', { name: '确认保存', exact: true }).click();
    await expect(page.getByRole('region', { name: '已保存查询', exact: true })).toBeVisible();
    expect(JSON.stringify(state.creates)).not.toContain('123456789012345678');
    expect(state.compiles[0]).not.toHaveProperty('parameters');
    expect(state.executes).toHaveLength(0);
    const runner = page.getByRole('region', { name: '已保存查询', exact: true });
    await expect(runner.getByRole('combobox', { name: '最低金额参数方式' })).toHaveValue('missing');
    await runner.getByRole('combobox', { name: '最低金额参数方式' }).selectOption('value');
    await runner.locator('input[id="saved-最低金额"]').fill('1.000001');
    await runner.getByRole('button', { name: '运行保存查询', exact: true }).click();
    await expect(runner.getByText('9007199254740993.000001', { exact: true })).toBeVisible();
    expect(state.executes[0]).toEqual({ id: 'saved-1', body: { parameters: { 最低金额: '1.000001' } } });
    await page.getByRole('button', { name: /我的查询/ }).click();
    await page.getByRole('button', { name: '重命名查询 金额筛选', exact: true }).click();
    await page.getByRole('dialog', { name: '重命名查询', exact: true }).getByRole('textbox', { name: '查询名称', exact: true }).fill('我的金额查询');
    await page.getByRole('dialog').getByRole('button', { name: '确认保存', exact: true }).click();
    await expect(page.getByRole('heading', { name: '我的金额查询', exact: true })).toBeVisible();
    await page.getByRole('button', { name: '删除查询 我的金额查询', exact: true }).click();
    await page.getByRole('dialog').getByRole('button', { name: '确认删除', exact: true }).click();
    await expect(page.getByRole('region', { name: '已保存查询', exact: true })).toHaveCount(0);
    expect(state.writes).toEqual([{ method: 'PUT', ifMatch: '"created"' }, { method: 'DELETE', ifMatch: '"updated"' }]);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    expect(state.errors).toEqual([]); expect(state.unexpected).toEqual([]);
  });

  test(`可视化分组汇总、精确结果与共用模板 ${width}px`, async ({ page }) => {
    const state = await fixture(page); await page.setViewportSize({ width, height: 1000 }); await page.goto('/#query');
    await page.getByRole('tab', { name: '可视化查询', exact: true }).click();
    await page.getByRole('combobox', { name: '查询结果类型', exact: true }).selectOption('aggregate');
    await page.getByRole('button', { name: '添加条件', exact: true }).click();
    await page.getByRole('combobox', { name: '筛选运算符', exact: true }).selectOption('in');
    await page.getByRole('textbox', { name: '集合值，每行一个', exact: true }).fill('READY\nOLD');
    const config = page.getByRole('region', { name: '分组汇总配置', exact: true });
    await config.getByRole('checkbox', { name: '状态', exact: true }).check();
    await config.getByRole('combobox', { name: '指标1汇总方式', exact: true }).selectOption('sum');
    await config.getByRole('combobox', { name: '指标1计算属性', exact: true }).selectOption('amount');
    await config.getByRole('textbox', { name: '指标1显示名称', exact: true }).fill('金额合计');
    await page.getByRole('button', { name: '运行查询', exact: true }).click();
    await expect(page.getByRole('table', { name: '分组汇总结果', exact: true }).getByText('9007199254740993.000001', { exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: '新建实例', exact: true })).toHaveCount(0);
    expect(state.queries[0]).toMatchObject({ select: [], aggregate: { groupBy: ['state'], measures: [{ id: 'm0', op: 'sum', field: 'amount', name: '金额合计' }] } });
    await page.getByRole('button', { name: '保存当前查询', exact: true }).click();
    await page.getByRole('dialog').getByRole('textbox', { name: '查询名称', exact: true }).fill('按状态汇总');
    await page.getByRole('dialog').getByRole('button', { name: '确认保存', exact: true }).click();
    await expect(page.getByRole('region', { name: '已保存查询', exact: true })).toBeVisible();
    expect(state.creates[0]).toMatchObject({ source: { kind: 'visual' }, parameters: [{ name: '条件1', dataType: 'string', array: true }], query: { aggregate: state.queries[0].aggregate } });
    expect(JSON.stringify(state.creates[0])).not.toContain('READY');
    expect(state.executes).toHaveLength(0);
    await page.getByRole('region', { name: '已保存查询', exact: true }).getByRole('combobox', { name: '条件1参数方式', exact: true }).selectOption('value');
    await page.getByRole('textbox', { name: '条件1参数值，每行一个', exact: true }).fill('READY\nOLD');
    await page.getByRole('button', { name: '运行保存查询', exact: true }).click();
    await expect(page.getByRole('region', { name: '已保存查询', exact: true }).getByText('9007199254740993.000001', { exact: true })).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    expect(state.errors).toEqual([]); expect(state.unexpected).toEqual([]);
  });
}

for (const width of [1440, 390]) test(`团队快照订阅与撤销 ${width}px`, async ({ page }) => {
  await fixture(page);
  await page.setViewportSize({ width, height: 900 });
  const record = { id: 'team', etag: 'tpl', groupId: 'review', shared: true, name: '每日报告',
    query: { from: { schemaId: 'orders' }, select: ['state'], page: { limit: 1 } }, parameters: [], source: { kind: 'visual' } };
  let subscribed = false;
  const info = { id: 'config', resultRevision: 1, intervalMinutes: 15, expiresAt: '2026-12-13T00:00:00Z', checkedAt: '2026-12-12T00:00:00Z', failed: false };
  await page.route('**/api/data/capabilities', route => route.fulfill({ json: { backend: 'mysql', operations: ['query'], savedQueries: true, savedQuerySharing: true, savedQuerySnapshots: true } }));
  await page.route('**/api/data/saved-queries?*', route => route.fulfill({ json: { data: [record], hasMore: false } }));
  await page.route('**/api/data/saved-queries/team', route => route.fulfill({ json: record }));
  await page.route('**/api/data/saved-queries/team/snapshot', route => {
    if (route.request().method() === 'POST') {
      expect(route.request().headers()['if-match']).toBe('"tpl"');
      expect(route.request().postDataJSON()).toEqual({ parameters: {}, intervalMinutes: 15 });
      subscribed = true;
    }
    if (route.request().method() === 'DELETE') {
      expect(route.request().headers()['if-match']).toBe('"config"');
      subscribed = false;
      return route.fulfill({ status: 204 });
    }
    return route.fulfill({ contentType: 'application/json', body: JSON.stringify(subscribed ? info : null) });
  });
  await page.route('**/api/data/saved-queries/team/snapshot/result', route => route.fulfill({ json: {
    data: [{ id: 'row', values: { state: '已复核' } }], fields: [{ id: 'state', name: '状态', dataType: 'string' }], hasMore: false,
  } }));
  await page.goto('/#query');
  await page.getByRole('button', { name: '我的查询', exact: true }).click();
  await page.getByRole('button', { name: '共享给我的' }).click();
  await page.getByRole('button', { name: '每日报告', exact: true }).click();
  const panel = page.getByRole('region', { name: '我的查询快照' });
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click();
    const select = panel.getByLabel('快照刷新');
    await select.focus();
    await expect(select).toBeFocused();
    await select.selectOption('15');
    await panel.getByRole('button', { name: '订阅查询变更' }).press('Enter');
    await expect(panel.getByRole('status')).toContainText('结果修订 1');
    await panel.getByRole('button', { name: '查看快照结果' }).click();
    await expect(panel.getByRole('cell', { name: '已复核' })).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true);
    await panel.getByRole('button', { name: '取消订阅并删除快照' }).click();
    await expect(panel.getByRole('table')).toHaveCount(0);
  }
  expect(subscribed).toBe(false);
});

for (const width of [1440, 390]) for (const theme of ['deep', 'light']) {
  test(`SQLite 分组汇总与纯聚合转 SQL ${theme} ${width}`, async ({ page }) => {
    const state = await fixture(page, true);
    await page.setViewportSize({ width, height: 900 });
    await page.addInitScript(value => localStorage.setItem('agentforge.theme', value), theme);
    await page.goto('/#query');
    const visual = page.getByRole('tab', { name: '可视化查询', exact: true });
    const sql = page.getByRole('tab', { name: 'OntologySQL', exact: true });
    const lines = page.getByLabel('OntologySQL 编辑器', { exact: true }).locator('.cm-line');
    await visual.click();
    const mode = page.getByRole('combobox', { name: '查询结果类型', exact: true });
    await mode.focus();
    await expect(mode).toBeFocused();
    await expect(page.getByText('已选 0 项', { exact: true })).toBeVisible();
    await mode.selectOption('aggregate');
    const config = page.getByRole('region', { name: '分组汇总配置' });
    const group = config.getByRole('checkbox', { name: '状态', exact: true });
    await group.check();
    await config.getByLabel('指标1汇总方式').selectOption('sum');
    await config.getByLabel('指标1计算属性').selectOption('amount');
    await config.getByLabel('指标1显示名称').fill('金额合计');
    await page.getByRole('button', { name: '运行查询', exact: true }).click();
    const value = page.getByText('18446744073709551613', { exact: true });
    await value.scrollIntoViewIfNeeded();
    await expect(value).toBeInViewport();
    expect(state.queries[0]).toEqual({
      from: { schemaId: 'orders' }, select: [], page: { limit: 25 },
      aggregate: { groupBy: ['state'], measures: [{ id: 'm0', op: 'sum', field: 'amount', name: '金额合计' }] },
    });
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);

    await sql.click();
    await expect(lines).toHaveText(sqliteGroupedSQL);
    await visual.click();
    await expect(group).toBeChecked();
    await group.uncheck();
    await sql.click();
    await expect(lines).toHaveText(sqliteTotalSQL);
    expect(state.queries).toHaveLength(1);
    expect(state.errors).toEqual([]); expect(state.unexpected).toEqual([]);
  });
}
