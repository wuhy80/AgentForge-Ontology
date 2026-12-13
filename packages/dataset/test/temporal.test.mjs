import assert from 'node:assert/strict';
import { test } from 'node:test';
import { DataSet } from '../dist/index.js';

test('业务时点保持微秒精度，绑定不冻结当前时点，续页不能改变时点', async () => {
  const at = '2026-12-13T00:00:00.123456Z';
  const calls = [];
  const transport = {
    async bind(query) { return { query, fields: [] }; },
    async query(query) { calls.push(query); return { asOf: calls.length === 1 ? at : '2026-12-14T00:00:00.000000Z', data: [], fields: [], hasMore: calls.length === 1, ...(calls.length === 1 ? { nextCursor: 'cursor' } : {}) }; }
  };
  const base = DataSet.from(transport, { schemaId: 'model' });
  const past = base.asOf('2026-12-13T08:00:00.123456+08:00');
  assert.equal(past.toQuery().asOf, at);
  assert.equal(base.toQuery().asOf, undefined);
  assert.equal(past.asOf().toQuery().asOf, undefined);
  for (const invalid of ['2026-02-30T00:00:00Z', '2026-12-13T00:00:00', '2026-12-13T00:00:00.1234567Z']) assert.throws(() => base.asOf(invalid));
  const bound = await base.bind();
  assert.equal(bound.toQuery().asOf, undefined);
  const page = await bound.execute();
  assert.equal(page.result.asOf, at);
  await assert.rejects(page.nextPage(), /时点/);
});
