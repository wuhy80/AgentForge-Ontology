# TypeScript DataSet SDK

单继承的全局查询可用 `.includeSubtypes()` 显式启用，`.includeSubtypes(false)` 恢复精确类型。查询派生后须重新绑定，服务端每次执行重新检查类型族及权限；结果的 `schemaId` 是真实具体模型，相同 `id` 可以分别属于不同类型。调用方读取和编辑时须保留这一复合身份。范围见[包含子类型的查询](../../docs/数据查询/DataSet.md#包含子类型的查询)。

继承族定义更新仍由管理接口执行，SDK不发布或恢复模型。两阶段[退役/移除](../../docs/发布与迁移.md#继承族字段退役与物理移除)后按当前定义及授权重新执行，旧游标失效；永久删除标记不是可查询字段，旧绑定不能改绑到同名新字段或恢复已删ID。

关系有效时间查询可用 `dataset.asOf('2026-12-13T08:00:00.123456+08:00')` 指定，保留微秒精度；调用 `.asOf()` 恢复运行时当前。构造和绑定不冻结当前时点，执行结果的 `asOf` 表示首个请求的统一时点，续页检查它保持一致。历史查询使用当前对象值及授权，完整语义见[关系查询时点](../../docs/数据查询/DataSet.md#关系查询时点)。

首批SDK位于本目录，包名 `@agentforge/ontology-dataset`，当前仅在仓库内构建，未发布npm。运行时没有第三方依赖；Node.js 22.12+用于构建和测试，浏览器使用现有Cookie会话及内存CSRF。公共查询语义、权限和能力范围唯一见[DataSet](../../docs/数据查询/DataSet.md)。

```powershell
cd packages/dataset
npm.cmd ci
npm.cmd test
```

构建产物为ESM及TypeScript声明，位于忽略的dist目录。其他项目可显式构建后通过本地包依赖使用；SDK不依赖Ontology工作台、服务端私有源码或数据库。npm发布、CDN分发和其他语言SDK尚未开放。

下面使用已登录的浏览器会话。`session`由应用现有会话接口恢复，不能把CSRF、密码或查询结果写入配置、日志或浏览器持久存储。

```typescript
import { DataSet, createBrowserTransport } from '@agentforge/ontology-dataset';

const transport = createBrowserTransport({
  csrfToken: () => session.csrfToken,
  onUnauthorized: () => showLogin(),
});

const draft = DataSet.from(transport, { category: '业务', schema: '工单' })
  .select('代码', '金额')
  .where({ op: 'gte', field: '金额', value: '9007199254740993.001' })
  .orderBy('代码', 'asc')
  .limit(25);

const bound = await draft.bind();
const first = await bound.execute();
render(first.result);
const second = await first.nextPage();
if (second) render(second.result);
```

`from/fromSpec/select/where/orderBy/limit/aggregate/rows`只构造新的查询对象，不读取业务数据。where追加AND，select和orderBy替换对应配置；派生对象、输入表达式及导出的toQuery快照相互独立。绑定后的投影、条件、排序或关联作用域变更需要重新bind，已绑定源Schema仍保留原ID；改名或同名新建不接管原绑定。

bind调用 `POST /data/query/bind`，由服务端将名称解析成稳定Schema/field ID，并返回安全输出字段；只读取元数据和当前授权，不扫描业务行，也不创建持久定义。它不保证物理表就绪或以后执行成功。execute要求先bind，再调用原 `POST /data/query`；每页继续由后端校验当前权限、定义及来源，绑定计划不是授权令牌。`fromSpec`导入普通无游标QuerySpec后也须绑定，不能用导入标记绕过服务校验。

对已经绑定的对象再次调用 `bind()` 可刷新字段目录。重新绑定时以及导入关联行计划时，SDK 会核对返回的稳定 ID 计划，发现投影、条件或排序被改写便返回 `invalid_binding`。有效的空关联行末页可直接读取 `page.result.rows`，其值为空数组。

SDK保持int64、decimal及微秒时间的原始字符串，拒绝数值字段使用JavaScript number/BigInt；NULL和空字符串保留区别。页结果只能作为读取结果，修改它不会回写业务实例，也不会改变后续页的计划或游标。协议错误、未绑定执行、重复游标和未支持组合明确失败，不自动重绑名称、不重试或降级到本地数据。

批量翻页必须显式给出1～100页预算。到预算即停止，本页hasMore仍由服务端返回，不能将截取页数当作完整数据集；取消使用标准AbortSignal，保留AbortError或调用者reason。

```typescript
const controller = new AbortController();
for await (const page of bound.pages({ maxPages: 5, signal: controller.signal })) {
  render(page.result);
}

const totals = await DataSet.from(transport, { category: '业务', schema: '工单' })
  .aggregate({
    groupBy: ['状态'],
    measures: [
      { id: 'mCount', op: 'count', name: '数量' },
      { id: 'mSum', op: 'sum', field: '金额', name: '合计' },
    ],
  })
  .orderBy('mCount', 'desc')
  .bind();
render((await totals.execute()).result);
```

应用退出或替换账号时调用 `transport.invalidate()`，丢弃在途请求，并为新会话重新创建transport；不能把旧transport复用于新账号。

2026-11-16增加已有INNER Link关联计划，使用授权目录或SQL编译得到的稳定Schema、Link及属性ID。下面的变量代表调用方已有的稳定ID，不是业务名称：

```typescript
const linked = await DataSet.from(transport, { schemaId: orderSchemaId })
  .rows({
    nodes: [
      { id: 'n0', schemaId: orderSchemaId, alias: '订单' },
      { id: 'n1', schemaId: lineSchemaId, alias: '明细' },
    ],
    joins: [{ from: 'n0', to: 'n1', linkId: orderLineLinkId, direction: 'out' }],
  })
  .select(`n0.${orderCodeFieldId}`, `n1.${lineAmountFieldId}`)
  .limit(10)
  .bind();
const page = await linked.execute();
// rowMode:true，data:[]；每行保留values和全部节点的entities来源。
render(page.result.rows);
```

针对有属性的托管关联，在以上 `rows` 计划中使用 `.select('en1.' + quantityPropertyId)` 读取关系上的数量。筛选与排序使用相同引用，规则见[托管关系属性查询](../../docs/数据查询/DataSet.md#托管关系属性查询)。

节点依次n0..n4，每条INNER Link从已有节点接入一个新节点，支持分支和自关联。绑定同时检查各对象的definition.read/instance.query及各Link的definition.read/link.query；单模型绑定原权限条件保持不变。只读结果保留投影相同的不同对象匹配，行ID不能当实例ID使用，没有对象ETag；详情规则由[INNER Link查询复用](../../docs/数据查询/DataSet.md#inner-link查询复用2026-11-16已实现)维护。

via固定实例导航、LEFT、EXISTS及关系聚合仍拒绝。实体和关联映射仍由后端实际能力决定；SDK不额外开放HAVING、单位换算、全文、任意SQL、写入、团队保存、无界all或离线全集计算。三语言Function/Action隔离运行器不因此获得网络或业务查询能力。

`DataSet.fromSpec` 支持根对象查询的 `relation: { linkId, direction: 'out', operator: 'not_exists' }`，绑定和分页保留完整筛选条件。范围与授权见[单跳关联存在性筛选](../../docs/数据查询/DataSet.md#单跳关联存在性筛选2026-11-20)。

`createBrowserTransport`仅接受同源路径basePath，默认 `/api/data`；固定POST、Cookie、CSRF、禁止重定向、不缓存。默认20秒超时，可配置1～60000毫秒，响应8MiB预算在流读取时执行；401使该transport及其在途输出失效，应用退出时须显式invalidate。403保留服务端受控错误，不自动登录或更换身份。Node等其他环境可注入 `QueryTransport={bind,query}`，认证仍须遵守公开接口，SDK不代管密码、Cookie容器、OAuth或服务账号。

真实集成使用[跨服务验证](../../tests/integration/dataset_sdk_test.go)，Node子进程经公开TLS、Cookie/CSRF、OPA和独立MySQL测试库运行SDK；只有显式设置 `ONTOLOGY_TEST_DATASET_SDK=1` 才启用，缺node或dist时失败。使用隔离测试库运行父测试 `TestModelEvolutionSessionsAndOPAEndToEnd`；不要把默认开发数据库当作隔离fixture。浏览器transport单测使用模拟fetch，其结果与真实服务集成分别记录在[项目总览](../../docs/项目总览.md#当前实现与验证2026-11-06)。
