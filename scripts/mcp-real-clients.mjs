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
  const directory = await call('list_callables', { categoryId: config.category, limit: 100 });
  check(directory.data.some(item => item.id === config.action), `${name} discovers Action`);
  const actionDetail = await call('describe_callable', { definitionId: config.action });
  check(!JSON.stringify(actionDetail).includes('def main'), `${name} does not disclose source`);
  const arguments_ = { definitionId: config.action, input: { [config.actionInput]: '中文🙂' }, idempotencyKey: randomUUID() };
  const invocation = await call('invoke_action', arguments_);
  check(invocation.status === 'succeeded' && invocation.output[config.actionOutput] === '3', `${name} executes actual Python Action`);
  const replay = await call('invoke_action', arguments_);
  check(replay.id === invocation.id, `${name} invocation idempotency`);
  const result = await call('get_invocation', { invocationId: invocation.id });
  check(result.output[config.actionOutput] === '3', `${name} reads own result`);
  await denied(() => call('invoke_action', { ...arguments_, draftEtag: 'a'.repeat(64), idempotencyKey: randomUUID() }), `${name} rejects draft calls`, ['invalid_arguments']);
  return { query, invocation: invocation.id };
}

try {
  const dsh = await dshConnect(config.token);
  const independent = await sdkConnect(config.token);
  currentStage = 'baseline';
  const initial = [];
  for (const connection of [dsh, independent]) initial.push(await exercise(connection));
  currentStage = 'service-outage';
  await stage('interrupt-gateway');
  for (const connection of [dsh, independent]) await denied(() => connection.call('get_context'), `${connection.name} reports gateway unavailable`, [503]);
  await stage('restore-gateway');
  for (const connection of [dsh, independent]) check((await connection.call('query_objects', { query: initial[0].query })).data.length === 1, `${connection.name} recovers after outage`);
  currentStage = 'policy-revocation';
  await stage('revoke-policy');
  for (let i = 0; i < 2; i++) {
    const connection = [dsh, independent][i];
    await denied(() => connection.call('query_objects', { query: initial[i].query }), `${connection.name} checks live query revocation`);
    await denied(() => connection.call('get_invocation', { invocationId: initial[i].invocation }), `${connection.name} checks live Action revocation`);
  }
  currentStage = 'policy-restoration';
  await stage('restore-policy');
  for (const connection of [dsh, independent]) {
    const rows = await connection.call('query_objects', { query: initial[0].query });
    check(rows.data.length === 1, `${connection.name} rechecks restored policy`);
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
  process.stdout.write(`${JSON.stringify({ event: 'complete', checks, dsh: pkg('@deepseek-ai/dsh-mcp-client').version, sdk: pkg('@modelcontextprotocol/client').version })}\n`);
} catch {
  // Never include upstream error bodies, headers, arguments, or credentials.
  process.stderr.write(`MCP real-client verification failed at ${currentStage}\n`);
  process.exitCode = 1;
} finally {
  await Promise.allSettled(connections.map(connection => connection.close()));
  lines.close();
}
