import { createHash } from 'node:crypto';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import type { ApiClient } from '../../lib/api';
import type { DefinitionRecord, OntologySQLRequest, QueryContextModel } from '../../lib/types';
import { QueryPage } from './QueryPage';

vi.mock('./OntologySQLEditor', () => ({
  default: ({ text, onChange }: { text: string; onChange: (text: string) => void }) =>
    <textarea aria-label="OntologySQL 编辑器" value={text} onChange={(event) => onChange(event.target.value)} />,
}));

const model: QueryContextModel = {
  schemaId: 'orders', categoryId: 'business', category: '业务', name: '订单',
  fields: [{ id: 'amount', name: '金额', dataType: 'int64', filterable: true, sortable: true }],
};
const schema: DefinitionRecord = {
  status: 'active', etag: 'current',
  definition: { id: model.schemaId, tenantId: 'tenant', categoryId: model.categoryId, groupId: 'group', kind: 'schema', name: model.name,
    schema: { mode: 'schema_2_db', storageLayout: 'single', properties: model.fields } },
};

async function openAggregate(source = '') {
  const api = {
    dataCapabilities: vi.fn().mockResolvedValue({ aggregates: true }),
    queryContext: vi.fn().mockResolvedValue({ models: [model] }),
    analyzeOntologySQL: vi.fn(async ({ requestId, text }: OntologySQLRequest) => ({
      requestId, textHash: createHash('sha256').update(text).digest('hex'), ready: true, diagnostics: [], parameters: [],
      fields: [{ id: 'm0', name: '旧计数', dataType: 'int64' }],
      query: { from: { schemaId: model.schemaId }, select: [], aggregate: { measures: [{ id: 'm0', op: 'count', name: '旧计数' }] }, page: { limit: 25 } },
    })),
    query: vi.fn(), queryOntologySQL: vi.fn(),
  } as unknown as ApiClient;
  render(<QueryPage api={api} categoryId={model.categoryId} schemas={[schema]} onModel={vi.fn()} />);
  if (source) fireEvent.change(await screen.findByLabelText('OntologySQL 编辑器'), { target: { value: source } });
  fireEvent.click(screen.getByRole('tab', { name: '可视化查询' }));
  const mode = await screen.findByLabelText('查询结果类型');
  await waitFor(() => expect(screen.getByRole('option', { name: '分组汇总' }).matches(':disabled')).toBe(false));
  if (!source) fireEvent.change(mode, { target: { value: 'aggregate' } });
  return api;
}

describe('QueryPage 纯聚合转 OntologySQL', () => {
  it('未选明细、筛选或排序时，仅计数也能从空白草稿生成 SQL，且不执行查询', async () => {
    const api = await openAggregate();
    fireEvent.change(screen.getByLabelText('指标1显示名称'), { target: { value: '订单数' } });
    fireEvent.click(screen.getByRole('tab', { name: 'OntologySQL' }));
    const editor = await screen.findByLabelText('OntologySQL 编辑器') as HTMLTextAreaElement;
    expect(editor.value).toBe('SELECT COUNT(*) AS "订单数"\nFROM "业务"."订单" AS "订单"\nLIMIT 25;');
    expect(api.query).not.toHaveBeenCalled();
    expect(api.queryOntologySQL).not.toHaveBeenCalled();
  });

  it('将计数改为求和后，切回 SQL 用新聚合替换旧稿', async () => {
    await openAggregate('SELECT COUNT(*) AS "旧计数" FROM "业务"."订单" LIMIT 25;');
    fireEvent.change(screen.getByLabelText('指标1汇总方式'), { target: { value: 'sum' } });
    fireEvent.change(screen.getByLabelText('指标1计算属性'), { target: { value: 'amount' } });
    fireEvent.change(screen.getByLabelText('指标1显示名称'), { target: { value: '金额合计' } });
    fireEvent.click(screen.getByRole('tab', { name: 'OntologySQL' }));
    const editor = await screen.findByLabelText('OntologySQL 编辑器') as HTMLTextAreaElement;
    expect(editor.value).toBe('SELECT SUM("订单"."金额") AS "金额合计"\nFROM "业务"."订单" AS "订单"\nLIMIT 25;');
  });

  it('删除全部指标后提示校验错误并保留可视化草稿', async () => {
    await openAggregate();
    fireEvent.click(screen.getByRole('button', { name: '删除指标1' }));
    fireEvent.click(screen.getByRole('tab', { name: 'OntologySQL' }));
    expect((await screen.findByRole('alert')).textContent).toContain('请选择 1–20 项汇总指标');
    expect(screen.getByRole('tab', { name: '可视化查询' }).getAttribute('aria-selected')).toBe('true');
    expect(screen.queryByLabelText('指标1汇总方式')).toBeNull();
  });
});
