import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { ApiClient, ApiError } from '../../lib/api';
import type { SavedQuery } from '../../lib/types';
import { SavedQueries } from './SavedQueries';

const record: SavedQuery = { id: 'saved', name: '订单筛选', etag: 'saved-etag', createdAt: '2026-11-08T00:00:00Z', updatedAt: '2026-11-08T00:00:00Z', source: { kind: 'ontology-sql', text: 'SELECT "旧名称" FROM "旧模型" WHERE "金额" >= :最低金额', defaultCategoryId: 'category' }, query: { from: { schemaId: 'stable-orders' }, select: ['amount'], where: { op: 'gte', field: 'amount', parameter: '最低金额' }, page: { limit: 25 } }, parameters: [{ name: '最低金额', dataType: 'decimal', nullable: false, precision: 24, scale: 6 }] };
function fixture() {
  const api = { dataCapabilities: vi.fn().mockResolvedValue({ savedQueries: true }), listSavedQueries: vi.fn().mockResolvedValue({ data: [record], hasMore: false }), getSavedQuery: vi.fn().mockResolvedValue(record), queryContext: vi.fn().mockResolvedValue({ models: [{ schemaId: 'stable-orders', fields: [{ id: 'amount', name: '最新金额', dataType: 'decimal', precision: 24, scale: 6 }] }] }), executeSavedQuery: vi.fn().mockResolvedValue({ data: [{ id: 'row', values: { amount: '9007199254740993.000001' } }], fields: [{ id: 'amount', name: '最新金额', dataType: 'decimal' }], hasMore: true, nextCursor: 'signed-cursor' }), createSavedQuery: vi.fn().mockResolvedValue(record), updateSavedQuery: vi.fn().mockImplementation(async (_id, input) => ({ ...record, ...input, etag: 'renamed' })), deleteSavedQuery: vi.fn().mockResolvedValue(undefined) };
  const capture = vi.fn().mockResolvedValue({ query: record.query, parameters: record.parameters, source: record.source });
  const onDenied = vi.fn();
  const view = render(<SavedQueries api={api as unknown as ApiClient} capture={capture} onDenied={onDenied}><p>原查询草稿</p></SavedQueries>);
  return { api, capture, onDenied, view };
}
async function load() { fireEvent.click(await screen.findByRole('button', { name: /我的查询/ })); fireEvent.click(await screen.findByRole('button', { name: '订单筛选' })); await screen.findByRole('button', { name: '运行保存查询' }); }

describe('保存查询目录与稳定模板运行', () => {
  it('按当前权限预览完整关联汇总，撤权后不能再查看旧计划', async () => {
    const { api, onDenied } = fixture();
    const plan: SavedQuery = { ...record, shared: true, query: {
      from: { schemaId: 'stable-orders' }, select: [], page: { limit: 10 },
      rows: { nodes: [{ id: 'a', schemaId: 'stable-orders', alias: '订单' }, { id: 'b', schemaId: 'details', alias: '明细' }],
        joins: [{ from: 'a', to: 'b', linkId: 'order-items', direction: 'in', type: 'left' }] },
      where: { op: 'and', args: [{ op: 'gte', field: 'b.amount', parameter: '最低金额' }, { op: 'isNotNull', field: 'a.state' }] },
      aggregate: { groupBy: ['a.state'], measures: [{ id: 'm0', op: 'sum', field: 'b.amount', name: '总额' }] },
      orderBy: [{ field: 'm0', direction: 'desc' }],
    } };
    api.getSavedQuery.mockResolvedValue(plan);
    fireEvent.click(await screen.findByRole('button', { name: '我的查询' }));
    const preview = await screen.findByRole('button', { name: '预览计划 订单筛选' });
    fireEvent.click(preview);
    const dialog = await screen.findByRole('dialog', { name: '查询计划' });
    expect(within(dialog).getByText('关联行汇总 · 每页 10 条')).toBeTruthy();
    expect(within(dialog).getByText('a → b · LEFT · 反向 · order-items')).toBeTruthy();
    expect(within(dialog).getByText(/b.amount 大于或等于 参数「最低金额」 且 a.state 不为空值/)).toBeTruthy();
    expect(JSON.parse(dialog.querySelector('pre')!.textContent!)).toEqual({ query: plan.query, parameters: plan.parameters });
    expect(dialog.textContent).not.toContain(record.source.text);
    fireEvent.click(within(dialog).getByRole('button', { name: '关闭对话框' }));
    api.getSavedQuery.mockRejectedValue(new ApiError(403, 'forbidden', '查询权限已撤销'));
    fireEvent.click(preview);
    await waitFor(() => expect(onDenied).toHaveBeenCalledWith('查询权限已撤销'));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(api.queryContext).not.toHaveBeenCalled();
    expect(api.executeSavedQuery).not.toHaveBeenCalled();
  });
  it('关联模板读取各模型枚举，按匹配行展示来源、续页并在目标撤权时清除', async () => {
    const { api, onDenied } = fixture();
    const joined: SavedQuery = { ...record, query: { ...record.query, rows: { nodes: [{ id: 'n0', schemaId: 'stable-orders', alias: '订单' }, { id: 'n1', schemaId: 'details', alias: '明细' }], joins: [{ from: 'n0', to: 'n1', linkId: 'relation', direction: 'out' }] }, select: ['n1.amount'], where: { op: 'gte', field: 'n1.amount', parameter: '最低金额' } } };
    api.getSavedQuery.mockResolvedValue(joined);
    api.queryContext.mockImplementation(async ({ schemaId }) => ({ models: [{ schemaId, fields: [{ id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 6 }] }] }));
    api.executeSavedQuery.mockResolvedValue({ rowMode: true, data: [], fields: [{ id: 'n1.amount', name: '明细.金额', dataType: 'decimal' }], rows: [{ id: 'tuple', values: { 'n1.amount': '9007199254740993.000001' }, entities: [{ nodeId: 'n0', schemaId: 'stable-orders', instanceId: 'order-1' }, { nodeId: 'n1', schemaId: 'details', instanceId: 'detail-2' }] }], hasMore: true, nextCursor: 'row-cursor' });
    await load();
    await waitFor(() => expect(api.queryContext).toHaveBeenCalledTimes(2));
    expect(api.executeSavedQuery).not.toHaveBeenCalled();
    fireEvent.change(screen.getByLabelText('最低金额参数方式'), { target: { value: 'value' } });
    fireEvent.change(screen.getByLabelText(/最低金额decimal/), { target: { value: '9007199254740993.000001' } });
    fireEvent.click(screen.getByRole('button', { name: '运行保存查询' }));
    const table = await screen.findByRole('table', { name: '关联行查询结果' });
    expect(within(table).getByText('detail-2')).toBeTruthy();
    expect(screen.getByText('本页 1 条')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /编辑实例|删除实例/ })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: '保存查询下一页' }));
    await waitFor(() => expect(api.executeSavedQuery).toHaveBeenCalledTimes(2));
    expect(api.executeSavedQuery.mock.calls[1].slice(0, 3)).toEqual(['saved', { 最低金额: '9007199254740993.000001' }, 'row-cursor']);
    api.executeSavedQuery.mockRejectedValue(new ApiError(403, 'forbidden', '明细查询权限已撤销'));
    await waitFor(() => expect(screen.getByRole('button', { name: '运行保存查询' }).matches(':disabled')).toBe(false));
    fireEvent.click(screen.getByRole('button', { name: '运行保存查询' }));
    await waitFor(() => expect(onDenied).toHaveBeenCalledWith('明细查询权限已撤销'));
    expect(screen.queryByRole('table', { name: '关联行查询结果' })).toBeNull();
  });
  it('旧后端没有声明保存查询能力时只显示原编写区', async () => {
    const api = { dataCapabilities: vi.fn().mockResolvedValue({}) } as unknown as ApiClient;
    render(<SavedQueries api={api} capture={vi.fn()} onDenied={vi.fn()}><p>原查询草稿</p></SavedQueries>);
    await waitFor(() => expect(api.dataCapabilities).toHaveBeenCalled());
    expect(screen.queryByRole('region', { name: '我的查询' })).toBeNull();
    expect(screen.getByText('原查询草稿')).toBeTruthy();
  });

  it('加载不执行，使用ID模板运行而不按旧SQL重绑；分页沿用执行实参且修改参数使续页失效', async () => {
    const { api } = fixture(); await load();
    expect(api.executeSavedQuery).not.toHaveBeenCalled();
    fireEvent.change(screen.getByLabelText('最低金额参数方式'), { target: { value: 'value' } });
    fireEvent.change(screen.getByLabelText(/最低金额decimal/), { target: { value: '9007199254740993.000001' } });
    fireEvent.click(screen.getByRole('button', { name: '运行保存查询' }));
    await screen.findByText('9007199254740993.000001');
    expect(api.executeSavedQuery.mock.calls[0].slice(0, 3)).toEqual(['saved', { 最低金额: '9007199254740993.000001' }, undefined]);
    fireEvent.click(screen.getByRole('button', { name: '保存查询下一页' }));
    await waitFor(() => expect(api.executeSavedQuery).toHaveBeenCalledTimes(2));
    expect(api.executeSavedQuery.mock.calls[1].slice(0, 3)).toEqual(['saved', { 最低金额: '9007199254740993.000001' }, 'signed-cursor']);
    fireEvent.change(screen.getByLabelText(/最低金额decimal/), { target: { value: '1.000000' } });
    expect(screen.getByRole('button', { name: '保存查询下一页' }).matches(':disabled')).toBe(true);
  });

  it('重命名保留查询身份且使用读取时ETag，失效标题可直接删除', async () => {
    const { api } = fixture();
    fireEvent.click(await screen.findByRole('button', { name: /我的查询/ }));
    fireEvent.click(await screen.findByRole('button', { name: '重命名查询 订单筛选' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByRole('textbox', { name: '查询名称' }), { target: { value: '改名查询' } });
    fireEvent.click(within(dialog).getByRole('button', { name: '确认保存' }));
    await waitFor(() => expect(api.updateSavedQuery).toHaveBeenCalledTimes(1));
    expect(api.updateSavedQuery.mock.calls[0].slice(0, 3)).toEqual(['saved', { name: '改名查询', query: record.query, parameters: record.parameters, source: record.source }, 'saved-etag']);
    await screen.findByRole('button', { name: '删除查询 改名查询' });
    api.getSavedQuery.mockRejectedValue(new ApiError(403, 'forbidden', '已撤权'));
    fireEvent.click(screen.getByRole('button', { name: '删除查询 改名查询' }));
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: '确认删除' }));
    await waitFor(() => expect(api.deleteSavedQuery).toHaveBeenCalledTimes(1));
    expect(api.deleteSavedQuery.mock.calls[0].slice(0, 2)).toEqual(['saved', 'renamed']);
  });

  it.each([403, 404])('运行模板失效（%s）时清除模板、参数和结果', async (status) => {
    const { api, onDenied } = fixture(); await load();
    fireEvent.change(screen.getByLabelText('最低金额参数方式'), { target: { value: 'value' } });
    fireEvent.change(screen.getByLabelText(/最低金额decimal/), { target: { value: '1' } });
    fireEvent.click(screen.getByRole('button', { name: '运行保存查询' })); await screen.findByText('9007199254740993.000001');
    api.executeSavedQuery.mockRejectedValue(new ApiError(status, 'forbidden', '查询权限已撤销'));
    fireEvent.click(screen.getByRole('button', { name: '运行保存查询' }));
    await waitFor(() => expect(onDenied).toHaveBeenCalledWith('查询权限已撤销'));
    expect(screen.queryByRole('region', { name: '已保存查询' })).toBeNull();
    expect(screen.queryByText('9007199254740993.000001')).toBeNull();
    expect(screen.queryByLabelText('最低金额参数方式')).toBeNull();
  });

  it('创建响应丢失后不自动重试或重复创建，原草稿保留', async () => {
    const { api, capture } = fixture();
    api.createSavedQuery.mockRejectedValue(new ApiError(0, 'network_error', '网络中断'));
    fireEvent.click(await screen.findByRole('button', { name: '保存当前查询' }));
    fireEvent.change(screen.getByRole('textbox', { name: '查询名称' }), { target: { value: '待确认查询' } });
    fireEvent.click(screen.getByRole('button', { name: '确认保存' }));
    await screen.findByText('保存结果尚未确认，请先刷新「我的查询」核对，确认未保存后再创建。');
    expect(api.createSavedQuery).toHaveBeenCalledTimes(1);
    expect(capture).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('button', { name: '保存当前查询' }).matches(':disabled')).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: '刷新并核对' }));
    await waitFor(() => expect(api.listSavedQueries).toHaveBeenCalledTimes(1));
    expect(api.createSavedQuery).toHaveBeenCalledTimes(1);
    expect(screen.getByText('原查询草稿')).toBeTruthy();
  });

  it('创建提交后返回撤权时清除模板并要求先核对目录', async () => {
    const { api, onDenied } = fixture();
    api.createSavedQuery.mockRejectedValue(new ApiError(403, 'forbidden', '权限已改变'));
    fireEvent.click(await screen.findByRole('button', { name: '保存当前查询' }));
    fireEvent.change(screen.getByRole('textbox', { name: '查询名称' }), { target: { value: '待确认查询' } });
    fireEvent.click(screen.getByRole('button', { name: '确认保存' }));
    await waitFor(() => expect(onDenied).toHaveBeenCalledWith('权限已改变'));
    expect(screen.getByRole('button', { name: '保存当前查询' }).matches(':disabled')).toBe(true);
    expect(api.createSavedQuery).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole('region', { name: '已保存查询' })).toBeNull();
  });

  it('取消加载或切换用户后忽略旧响应', async () => {
    const { api, view } = fixture();
    let resolve!: (value: SavedQuery) => void;
    api.getSavedQuery.mockImplementation(() => new Promise((yes) => { resolve = yes; }));
    fireEvent.click(await screen.findByRole('button', { name: /我的查询/ }));
    fireEvent.click(await screen.findByRole('button', { name: '订单筛选' }));
    await waitFor(() => expect(api.getSavedQuery).toHaveBeenCalled());
    const signal = api.getSavedQuery.mock.calls[0][1] as AbortSignal;
    view.unmount();
    expect(signal.aborted).toBe(true);
    await act(async () => resolve(record));
    expect(screen.queryByRole('region', { name: '已保存查询' })).toBeNull();
  });
});
