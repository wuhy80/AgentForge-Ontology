import assert from 'node:assert/strict';
import { test } from 'node:test';
import { DataSet } from '../dist/index.js';

test('子类型意图保留到绑定和续页，结果保留具体类型与相同实例ID', async () => {
  const calls = [];
  const transport = {
    async bind(query) { return { query, fields: [{id:'field',name:'名称',dataType:'string'}] }; },
    async query(query) { calls.push(query); return {data:[{id:'same-id',schemaId:calls.length===1?'child-a':'child-b',etag:'state',values:{field:'值'}}],fields:[{id:'field',name:'名称',dataType:'string'}],hasMore:calls.length===1,...(calls.length===1?{nextCursor:'next'}:{})}; }
  };
  const base=DataSet.from(transport,{schemaId:'base'}).select('field').limit(1);
  const expanded=base.includeSubtypes();
  assert.equal(base.toQuery().includeSubtypes,undefined);
  assert.equal(expanded.toQuery().includeSubtypes,true);
  assert.equal(expanded.includeSubtypes(false).toQuery().includeSubtypes,undefined);
  const first=await (await expanded.bind()).execute();
  const next=await first.nextPage();
  assert.equal(first.result.data[0].schemaId,'child-a');
  assert.equal(next.result.data[0].schemaId,'child-b');
  assert.equal(first.result.data[0].id,next.result.data[0].id);
  assert.ok(calls.every(q=>q.includeSubtypes===true));
  const wrong=DataSet.fromSpec({...transport,async bind(query){return {query:{...query,includeSubtypes:false},fields:[{id:'field',name:'名称',dataType:'string'}]};}},expanded.toQuery());
  await assert.rejects(wrong.bind(),/绑定响应改变/);
});
