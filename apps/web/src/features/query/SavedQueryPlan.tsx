import { Dialog } from '../../components/Dialog';
import type { Expression, SavedQuery } from '../../lib/types';
import { aggregateLabels, operators } from './query';

function conditionText(condition: Expression): string {
  if (condition.args?.length) {
    const group = condition.args.map(conditionText);
    if (condition.op === 'not') return `非（${group[0]}）`;
    return `（${group.join(condition.op === 'and' ? ' 且 ' : ' 或 ')}）`;
  }
  const operator = operators.find((item) => item.value === condition.op)?.label ?? condition.op;
  const value = condition.parameter ? `参数「${condition.parameter}」` : JSON.stringify(condition.value);
  return [condition.field, operator, value].filter(Boolean).join(' ');
}

export function SavedQueryPlan({ record, onClose }: { record: SavedQuery; onClose: () => void }) {
  const { query, parameters } = record;
  const kind = query.aggregate ? (query.rows ? '关联行汇总' : '分组汇总') : (query.rows ? '关联行明细' : '对象明细');
  const direction = (value: 'in' | 'out') => value === 'out' ? '正向' : '反向';
  return <Dialog wide title="查询计划" description={record.name} onClose={onClose}>
    <div className="ontology-instance-details">
      <p>{kind} · 每页 {query.page.limit} 条</p>
      <dl>
        {query.asOf && <div><dt>关系有效时点</dt><dd>{query.asOf}（对象与权限按当前状态）</dd></div>}
        <div><dt>起始模型</dt><dd>{query.from.schemaId ?? query.from.schema}</dd></div>
        {query.includeSubtypes && <div><dt>查询范围</dt><dd>包括当前授权的具体子类型</dd></div>}
        {query.rows && <>
          <div><dt>查询角色</dt><dd>{query.rows.nodes.map((node) => `${node.alias}（${node.id}） · ${node.schemaId}`).join('\n')}</dd></div>
          <div><dt>关系连接</dt><dd>{query.rows.joins.map((join) =>
            `${join.from} → ${join.to} · ${join.type === 'left' ? 'LEFT' : 'INNER'} · ${direction(join.direction)} · ${join.linkId}`
          ).join('\n')}</dd></div>
        </>}
        {query.via && <div><dt>关系导航</dt><dd>{direction(query.via.direction)} · {query.via.linkId} · {query.via.instanceId}</dd></div>}
        {query.relation && <div><dt>关联条件</dt><dd>{query.relation.operator === 'exists' ? '存在' : '不存在'} · {direction(query.relation.direction)} · {query.relation.linkId}
          {query.relation.where && `\n${conditionText(query.relation.where)}`}</dd></div>}
        {query.where && <div><dt>筛选条件</dt><dd>{conditionText(query.where)}</dd></div>}
        {query.aggregate ? <>
          <div><dt>分组字段</dt><dd>{query.aggregate.groupBy?.join('、') || '所有匹配行'}</dd></div>
          <div><dt>汇总指标</dt><dd>{query.aggregate.measures.map((measure) =>
            `${measure.name ?? measure.id} · ${aggregateLabels[measure.op]} · ${measure.field ?? '全部匹配行'}`
          ).join('\n')}</dd></div>
        </> : <div><dt>投影字段</dt><dd>{query.select?.join('、') || '默认投影'}</dd></div>}
        {!!query.orderBy?.length && <div><dt>排序</dt><dd>{query.orderBy.map((order) => `${order.field} · ${order.direction === 'asc' ? '升序' : '降序'}`).join('\n')}</dd></div>}
        <div><dt>参数声明</dt><dd>{parameters?.map((param) => `${param.name} · ${param.dataType}${param.array ? ' 数组' : ''} · ${param.nullable ? '可为空' : '不可为空'}`).join('\n') || '无参数'}</dd></div>
      </dl>
      <details><summary tabIndex={0}>完整计划 JSON</summary><pre className="query-saved-source">{JSON.stringify({ query, parameters }, null, 2)}</pre></details>
    </div>
  </Dialog>;
}
