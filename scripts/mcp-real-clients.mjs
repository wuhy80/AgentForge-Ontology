// Opt-in integration driver. Credentials travel only over stdin and stay in
// memory. This loads the operator's installed DSH packages without changing
// their profile or calling a language model.
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { createInterface } from 'node:readline';
import { pathToFileURL } from 'node:url';
import { randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { isDeepStrictEqual } from 'node:util';

const lines = createInterface({ input: process.stdin, crlfDelay: Infinity });
const input = lines[Symbol.asyncIterator]();
const read = async () => {
  const line = await input.next();
  if (line.done) throw new Error('fixture input ended');
  return JSON.parse(line.value);
};
const config = await read();
const installed = createRequire(config.dshPackage);
const load = specifier => import(pathToFileURL(installed.resolve(specifier)).href);
const pkg = specifier => {
  let folder = dirname(installed.resolve(specifier));
  for (;;) {
    try { const value = JSON.parse(readFileSync(join(folder, 'package.json'), 'utf8')); if (value.name === specifier) return value; } catch { /* ascend from lib/dist */ }
    const parent = dirname(folder);
    if (parent === folder) throw new Error('installed client package metadata missing');
    folder = parent;
  }
};
const [{ Context }, { default: SystemPrompt }, { default: Tools }, bridge, sdk] = await Promise.all([
  load('@deepseek-ai/cordis'), load('@deepseek-ai/dsh-system-prompt'),
  load('@deepseek-ai/dsh-tools'), load('@deepseek-ai/dsh-mcp-client'), load('@modelcontextprotocol/client'),
]);
const stage = async event => {
  process.stdout.write(`${JSON.stringify({ event })}\n`);
  const result = await read();
  assert.equal(result.ok, true, `fixture stage ${event}`);
  return result;
};
let checks = 0;
const check = (value, message) => { assert.ok(value, message); checks++; };
const denied = async (call, message, expected = [403, 404]) => {
  let reason;
  try { await call(); } catch (error) {
    reason = error.status ?? error.data?.status;
    try { const problem = JSON.parse(error.message).error; reason = problem?.status ?? problem?.code ?? reason; } catch { /* transport error already has status */ }
  }
  check(expected.includes(reason), message);
};
const connections = [];
let currentStage = 'startup';

async function dshConnect(token) {
  const ctx = new Context();
  await ctx.plugin(SystemPrompt, { includeHarnessIdentity: false, includeRuntimeContext: false }).await();
  await ctx.plugin(Tools).await();
  const fiber = ctx.plugin(bridge, {
    serverName: 'ontology', transport: 'streamable-http', url: config.endpoint,
    headers: { Authorization: `Bearer ${token}` }, startupTimeoutMs: 20000,
    toolCallTimeoutMs: 20000, closeTimeoutMs: 5000, failOnStartupError: true,
    reconnect: { enabled: false },
  });
  try { await fiber.await(); } catch (error) { await ctx.fiber.dispose(); throw error; }
  const names = ctx.tools.definitions().map(tool => tool.name);
  check(names.length === 13 && names.every(name => name.startsWith('mcp__ontology__')), 'DSH registered all stable tools');
  const call = async (name, args = {}) => {
    const tool = ctx.tools.get(`mcp__ontology__${name}`);
    assert.ok(tool, `DSH tool ${name} registered`);
    const result = await tool.execute(args, { signal: AbortSignal.timeout(25000) });
    return result.structuredContent;
  };
  const result = { name: 'dsh', call, close: () => ctx.fiber.dispose(), status: () => bridge.connectionStatusOf(fiber)?.current?.() };
  connections.push(result);
  return result;
}

async function sdkConnect(token) {
  const client = new sdk.Client({ name: 'ontology-typescript-client-acceptance', version: '1' });
  const transport = new sdk.StreamableHTTPClientTransport(new URL(config.endpoint), { requestInit: { headers: { Authorization: `Bearer ${token}` } } });
  await client.connect(transport);
  const listing = await client.listTools();
  check(listing.tools.length === 13, 'independent TypeScript client discovered all tools');
  check(listing.tools.find(tool => tool.name === 'list_models').inputSchema.properties.limit.maximum === 50, 'model discovery advertises its actual page budget');
  const call = async (name, args = {}) => {
    const result = await client.callTool({ name, arguments: args });
    if (result.isError) throw new Error(JSON.stringify(result.structuredContent));
    return result.structuredContent;
  };
  const result = { name: 'typescript', call, close: () => client.close(), protocol: client.getNegotiatedProtocolVersion() };
  check(['2026-07-28', '2025-11-25', '2025-06-18', '2025-03-26'].includes(result.protocol), 'independent client negotiated supported protocol');
  connections.push(result);
  return result;
}

const tagOperators = ['exists', 'not_exists'];
const equal = (field, value) => ({ op: 'eq', field, value });
const visibleNote = { id: config.visible, schemaId: config.schema, values: {
  [config.code]: '客户端记录', [config.count]: '9007199254740993', [config.amount]: '123456789012345678.901',
} };
function tagQuery(notes, direction, operator, where) {
  const { tags } = config;
  const root = direction === 'out' ? notes : {
    from: { schemaId: tags.schema }, select: [tags.rank],
    orderBy: [{ field: tags.rank, direction: 'asc' }], page: notes.page,
  };
  return { ...root, relation: { linkId: tags.link, direction, operator, ...(where ? { where } : {}) } };
}
const matchingTagQuery = (notes, op) => tagQuery(notes, 'out', op, equal(config.tags.rank, '9007199254740993'));

async function checkRelationPage({ name, call }, query, expected) {
  const page = await call('query_objects', { query });
  const actual = page.data.map(({ id, schemaId, values }) => ({ id, schemaId, values: { ...values } }));
  const { direction, operator } = query.relation;
  check(page.hasMore === false && !page.nextCursor && isDeepStrictEqual(page.fields.map(field => field.id), query.select)
    && isDeepStrictEqual(actual, expected)
    && !JSON.stringify(page).includes(config.secretValue), `${name} exact ${direction} ${operator} page`);
}

async function exerciseRelationFilters(connection, notes) {
  const { tags } = config;
  const tag = (id, rank) => ({ id, schemaId: tags.schema, values: { [tags.rank]: rank } });
  const linked = [tag(tags.first, '9007199254740993'), tag(tags.second, '9007199254740994')];
  const hiddenParent = [tag(tags.hiddenParent, '9007199254740995')];
  const query = (direction, op, where) => tagQuery(notes, direction, op, where);
  const reject = (query, reason) => denied(() => connection.call('query_objects', { query }),
    `${connection.name} ${query.relation.operator} rejects ${reason}`, [403]);
  for (const op of tagOperators) {
    const exists = op === 'exists';
    // Two visible matches still yield one root. The adjacent lower rank is
    // linked but hidden, and would collide with the first rank as a JS Number.
    await checkRelationPage(connection, query('out', op), exists ? [visibleNote] : []);
    await checkRelationPage(connection, matchingTagQuery(notes, op), exists ? [visibleNote] : []);
    await checkRelationPage(connection, query('out', op, equal(tags.rank, '9007199254740992')), exists ? [] : [visibleNote]);
    // The third visible tag is attached only to an inaccessible note.
    await checkRelationPage(connection, query('in', op, equal(config.amount, '123456789012345678.901')), exists ? linked : hiddenParent);
    await checkRelationPage(connection, query('in', op, equal(config.amount, '123456789012345678.902')), exists ? [] : [...linked, ...hiddenParent]);
    await reject(query('out', op, { op: 'isNotNull', field: tags.secret }), 'hidden tag field');
    await reject(query('in', op, { op: 'isNotNull', field: config.secret }), 'hidden note field');
    await reject({ ...notes, relation: { linkId: config.blockedRelation, direction: 'out', operator: op } }, 'unauthorized Link');
  }
}

const temporalChecks = { dsh: 0, typescript: 0 };
async function exerciseTemporal(connection, cases) {
  const { name, call } = connection;
  const before = checks;
  let cursor;
  for (const test of cases) {
    const label = `${name} temporal ${currentStage} ${test.name}`;
    const query = structuredClone(test.query);
    if (test.resume) {
      assert.ok(cursor, label);
      query.page.cursor = cursor;
    }
    if (test.status !== 200) {
      await denied(() => call('query_objects', { query }), label, [test.status]);
      continue;
    }
    const page = await call('query_objects', { query });
    // Compare the full JSON response with the restricted direct Data call.
    // Opaque cursors belong to each caller and are tested by consuming them.
    const { nextCursor, ...result } = JSON.parse(JSON.stringify(page));
    if (test.result.hasMore) {
      assert.ok(typeof nextCursor === 'string' && nextCursor.length > 0, label);
      cursor = nextCursor;
    } else {
      assert.equal(nextCursor, undefined, label);
    }
    check(isDeepStrictEqual(result, test.result) && !JSON.stringify(page).includes(config.secretValue), label);
  }
  temporalChecks[name] += checks - before;
}

async function exercise(connection) {
  const { call, name } = connection;
  const context = await call('get_context');
  check(context != null, `${name} context`);
  const models = await call('list_models', { categoryId: config.category, limit: 50 });
  check(models.models.some(model => model.schemaId === config.schema), `${name} discovers authorized model`);
  check(!models.models.some(model => model.schemaId === config.hiddenSchema), `${name} hides unauthorized model`);
  const detail = await call('describe_model', { schemaId: config.schema });
  check(!JSON.stringify(detail).includes(config.secret), `${name} hides secret field directory`);
  const query = { from: { schemaId: config.schema }, select: [config.code, config.count, config.amount], page: { limit: 10 } };
  const rows = await call('query_objects', { query });
  check(rows.data.length === 1 && rows.data[0].id === config.visible, `${name} restricts rows`);
  check(rows.data[0].values[config.count] === '9007199254740993', `${name} preserves int64`);
  check(rows.data[0].values[config.amount] === '123456789012345678.901', `${name} preserves decimal`);
  check(!JSON.stringify(rows).includes(config.secretValue), `${name} hides secret values`);
  const row = await call('get_object', { schemaId: config.schema, entityId: config.visible });
  check(row.values[config.secret] === undefined, `${name} filters object columns`);
  await denied(() => call('get_object', { schemaId: config.schema, entityId: config.invisible }), `${name} rejects hidden row`);
  await denied(() => call('get_object', { schemaId: config.foreignSchema, entityId: config.foreignRow }), `${name} rejects foreign identity`);
  await denied(() => call('query_objects', { query: { ...query, select: [config.secret] } }), `${name} rejects explicit secret projection`);
  const text = 'SELECT "公开编码", "精确整数", "精确金额" FROM "MCP客户端验收"."受限笔记" LIMIT 10';
  const analysis = await call('analyze_query', { text });
  check(analysis.ready === true, `${name} analyzes Chinese query`);
  const sql = await call('query_ontology_sql', { text });
  check(sql.data.length === rows.data.length && sql.data[0].id === config.visible && sql.data[0].values[config.count] === rows.data[0].values[config.count], `${name} SQL shares authorization and precision`);
  const relatedQuery = (direction, instanceId = config.visible, linkId = config.relation) => ({
    ...query, via: { linkId, direction, instanceId },
  });
  for (const direction of ['out', 'in']) {
    const result = await call('query_objects', { query: relatedQuery(direction) });
    check(result.data.length === 1 && result.data[0].id === config.visible, `${name} filters ${direction} relation targets`);
    check(result.data[0].values[config.secret] === undefined, `${name} filters ${direction} relation projection`);
  }
  await denied(() => call('query_objects', { query: relatedQuery('out', config.invisible) }), `${name} rejects hidden relation anchor`);
  await denied(() => call('query_objects', { query: relatedQuery('out', config.visible, config.blockedRelation) }), `${name} requires Link query permission`);
  for (const type of ['inner', 'left']) {
    const joined = await call('query_objects', { query: {
      from: query.from,
      rows: {
        nodes: [{ id: 'n0', schemaId: config.schema, alias: '起点' }, { id: 'n1', schemaId: config.schema, alias: '终点' }],
        joins: [{ ...(type === 'left' ? { type } : {}), from: 'n0', to: 'n1', linkId: config.relation, direction: 'out' }],
      },
      select: [`n0.${config.code}`, `n1.${config.count}`], page: { limit: 10 },
    } });
    const entities = joined.rows?.[0]?.entities;
    check(joined.rowMode === true && joined.rows?.length === 1 && entities?.length === 2
      && entities.every(entity => entity.instanceId === config.visible), `${name} filters both endpoints of ${type} relations`);
  }
  const directory = await call('list_callables', { categoryId: config.category, limit: 100 });
  const invocations = [];
  for (const action of config.actions) {
    check(directory.data.some(item => item.id === action.id), `${name} discovers ${action.language} Action`);
    const actionDetail = await call('describe_callable', { definitionId: action.id });
    check(!/"source"\s*:|def main|function main|func Main/.test(JSON.stringify(actionDetail)), `${name} does not disclose ${action.language} source`);
    const arguments_ = { definitionId: action.id, input: { [action.input]: '中文🙂' }, idempotencyKey: randomUUID() };
    const invocation = await call('invoke_action', arguments_);
    check(invocation.status === 'succeeded' && invocation.output[action.output] === '3', `${name} executes actual ${action.language} Action`);
    const replay = await call('invoke_action', arguments_);
    check(replay.id === invocation.id, `${name} ${action.language} invocation idempotency`);
    const result = await call('get_invocation', { invocationId: invocation.id });
    check(result.output[action.output] === '3', `${name} reads own ${action.language} result`);
    await denied(() => call('invoke_action', { ...arguments_, draftEtag: 'a'.repeat(64), idempotencyKey: randomUUID() }), `${name} rejects draft calls`, ['invalid_arguments']);
    invocations.push(invocation.id);
  }
  return { query, relation: relatedQuery('out'), invocations };
}

try {
  const dsh = await dshConnect(config.token);
  const independent = await sdkConnect(config.token);
  currentStage = 'baseline';
  const initial = [];
  for (const connection of [dsh, independent]) initial.push(await exercise(connection));
  currentStage = 'relation-filters';
  for (const connection of [dsh, independent]) await exerciseRelationFilters(connection, initial[0].query);
  currentStage = 'temporal';
  for (const connection of [dsh, independent]) await exerciseTemporal(connection, config.temporal);
  currentStage = 'service-outage';
  await stage('interrupt-gateway');
  for (const connection of [dsh, independent]) await denied(() => connection.call('get_context'), `${connection.name} reports gateway unavailable`, [503]);
  await stage('restore-gateway');
  for (const connection of [dsh, independent]) check((await connection.call('query_objects', { query: initial[0].query })).data.length === 1, `${connection.name} recovers after outage`);
  currentStage = 'temporal-link-revocation';
  const linkRevoked = await stage('revoke-temporal-link');
  for (const connection of [dsh, independent]) await exerciseTemporal(connection, linkRevoked.temporal);
  currentStage = 'neighbor-revocation';
  const neighborRevoked = await stage('revoke-neighbor');
  for (const connection of [dsh, independent]) {
    await exerciseTemporal(connection, neighborRevoked.temporal);
    const notes = initial[0].query;
    const page = await connection.call('query_objects', { query: notes });
    check(page.data.length === 1 && page.data[0].id === config.visible, `${connection.name} retains root query permission`);
    for (const op of tagOperators) {
      const query = matchingTagQuery(notes, op);
      await denied(() => connection.call('query_objects', { query }), `${connection.name} ${op} rechecks neighbor permission`, [403]);
    }
  }
  currentStage = 'policy-revocation';
  await stage('revoke-policy');
  for (let i = 0; i < 2; i++) {
    const connection = [dsh, independent][i];
    await denied(() => connection.call('query_objects', { query: initial[i].query }), `${connection.name} checks live query revocation`);
    await denied(() => connection.call('query_objects', { query: initial[i].relation }), `${connection.name} checks live relation revocation`);
    for (const invocationId of initial[i].invocations) {
      await denied(() => connection.call('get_invocation', { invocationId }), `${connection.name} checks live Action revocation`);
    }
  }
  currentStage = 'policy-restoration';
  const restored = await stage('restore-policy');
  for (const connection of [dsh, independent]) {
    await exerciseTemporal(connection, restored.temporal);
    const rows = await connection.call('query_objects', { query: initial[0].query });
    check(rows.data.length === 1, `${connection.name} rechecks restored policy`);
    for (const op of tagOperators) {
      await checkRelationPage(connection, matchingTagQuery(initial[0].query, op), op === 'exists' ? [visibleNote] : []);
    }
  }
  currentStage = 'credential-revocation';
  await stage('revoke-credential');
  for (const connection of [dsh, independent]) await denied(() => connection.call('get_context'), `${connection.name} rejects revoked credential on existing transport`, [401]);
  await dsh.close(); await independent.close();
  currentStage = 'credential-rotation';
  const rotated = await stage('rotate-credential');
  const reconnected = await dshConnect(rotated.token);
  const rows = await reconnected.call('query_objects', { query: initial[0].query });
  check(rows.data.length === 1, 'DSH reconnects with rotated credential');
  await reconnected.close();
  currentStage = 'done';
  process.stdout.write(`${JSON.stringify({ event: 'complete', checks, temporal: temporalChecks, dsh: pkg('@deepseek-ai/dsh-mcp-client').version, sdk: pkg('@modelcontextprotocol/client').version })}\n`);
} catch {
  // Never include upstream error bodies, headers, arguments, or credentials.
  process.stderr.write(`MCP real-client verification failed at ${currentStage}\n`);
  process.exitCode = 1;
} finally {
  await Promise.allSettled(connections.map(connection => connection.close()));
  lines.close();
}
