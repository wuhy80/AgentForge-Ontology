import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ApiError, type ApiClient } from '../../lib/api'
import type { RecordHistoryDetail, RecordHistoryPage } from '../../lib/types'
import { RecordHistoryPanel } from './RecordHistoryPanel'

afterEach(cleanup)
const entry = { id: 'revision', operation: 'update' as const, actorId: 'author', createdAt: '2026-12-13T01:00:00Z', changedFieldIds: ['amount'] }
const record = { id: 'record', schemaId: 'model', etag: 'restored', values: { amount: '9007199254740993.001' } }
const detail: RecordHistoryDetail = { entry, deleted: false, currentEtag: 'current', fields: [{ id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 3 }],
  changes: [{ fieldId: 'amount', before: '9007199254740993.001', after: null }],
  restoreChanges: [{ fieldId: 'amount', before: null, after: '9007199254740993.001', restorable: true }] }
function setup(value = detail) {
  const api = { dataCapabilities: vi.fn().mockResolvedValue({ recordHistory: true, recordHistoryRestore: true }),
    getRecordHistory: vi.fn().mockResolvedValue({ data: [entry], hasMore: false, deleted: value.deleted } as RecordHistoryPage), getRecordHistoryDetail: vi.fn().mockResolvedValue(value),
    restoreRecordHistory: vi.fn().mockResolvedValue({ instance: record, restoredRevisionId: 'revision', recreated: false }) }
  const onRestored = vi.fn()
  render(<RecordHistoryPanel api={api as unknown as ApiClient} schemaId="model" recordId="record" onRestored={onRestored} />)
  return { api, onRestored }
}
async function select() {
  await userEvent.click(screen.getByRole('button', { name: '查看历史' }))
  await userEvent.click(await screen.findByRole('button', { name: /^修改/ }))
  await screen.findByRole('heading', { name: '恢复预览' })
}
describe('记录变更历史', () => {
  it('空页带续页时仍可读取更早的可见历史', async () => {
    const { api } = setup()
    api.getRecordHistory.mockResolvedValueOnce({ data: [], hasMore: true, nextCursor: 'after-hidden', deleted: false })
    await userEvent.click(screen.getByRole('button', { name: '查看历史' }))
    await screen.findByText(/暂无可见变更/)
    await userEvent.click(screen.getByRole('button', { name: '读取更早记录' }))
    await screen.findByRole('button', { name: /^修改/ })
    expect(api.getRecordHistory).toHaveBeenLastCalledWith('model', 'record', 'after-hidden', expect.any(AbortSignal))
  })

  it('按需加载，核对精确差异后携带强并发凭证恢复', async () => {
    const { api, onRestored } = setup()
    expect(api.dataCapabilities).not.toHaveBeenCalled()
    await select()
    expect(screen.getAllByText('9007199254740993.001')).toHaveLength(2)
    await userEvent.click(screen.getByRole('button', { name: '恢复所选字段' }))
    expect(api.restoreRecordHistory).not.toHaveBeenCalled()
    await userEvent.click(screen.getByRole('button', { name: '确认恢复' }))
    await waitFor(() => expect(onRestored).toHaveBeenCalledWith(record))
    expect(api.restoreRecordHistory).toHaveBeenCalledWith('model', 'record', 'revision', { fieldIds: ['amount'], idempotencyKey: expect.any(String) }, { etag: 'current' }, expect.any(AbortSignal))
  })
  it('结果未知时锁定选择并使用原请求重试', async () => {
    const { api } = setup()
    api.restoreRecordHistory.mockRejectedValueOnce(new ApiError(0, 'network_error', '连接中断'))
    await select()
    await userEvent.click(screen.getByRole('button', { name: '恢复所选字段' }))
    await userEvent.click(screen.getByRole('button', { name: '确认恢复' }))
    await screen.findByText(/恢复结果尚未确认/)
    expect((screen.getByRole('checkbox', { name: '金额' }) as HTMLInputElement).disabled).toBe(true)
    await userEvent.click(screen.getByRole('button', { name: '重试原恢复' }))
    await waitFor(() => expect(api.restoreRecordHistory).toHaveBeenCalledTimes(2))
    expect(api.restoreRecordHistory.mock.calls[1].slice(0, 5)).toEqual(api.restoreRecordHistory.mock.calls[0].slice(0, 5))
  })
  it('并发冲突刷新历史，不自动发起第二次恢复', async () => {
    const { api } = setup()
    api.restoreRecordHistory.mockRejectedValueOnce(new ApiError(412, 'precondition_failed', '实例已被修改'))
    await select()
    await userEvent.click(screen.getByRole('button', { name: '恢复所选字段' }))
    await userEvent.click(screen.getByRole('button', { name: '确认恢复' }))
    await screen.findByText('实例已被修改')
    await waitFor(() => expect(api.getRecordHistory).toHaveBeenCalledTimes(2))
    expect(api.restoreRecordHistory).toHaveBeenCalledTimes(1)
    expect(screen.queryByRole('button', { name: '确认恢复' })).toBeNull()
  })
  it('删除重建使用不存在前提，区分缺失值与空值', async () => {
    const deleted = { ...detail, deleted: true, currentEtag: undefined, restoreChanges: [{ fieldId: 'amount', after: null, restorable: true }] }
    const { api } = setup(deleted)
    await userEvent.click(screen.getByRole('button', { name: '查看历史' }))
    await userEvent.click(await screen.findByRole('button', { name: /^修改/ }))
    await screen.findByRole('heading', { name: '重建记录预览' })
    expect(screen.getByText('不存在')).toBeTruthy()
    await userEvent.click(screen.getByRole('button', { name: '恢复已删除记录' }))
    await userEvent.click(screen.getByRole('button', { name: '确认恢复' }))
    await waitFor(() => expect(api.restoreRecordHistory).toHaveBeenCalled())
    expect(api.restoreRecordHistory.mock.calls[0][4]).toEqual({ absent: true })
  })
  it('旧服务不发起历史请求', async () => {
    const { api } = setup()
    api.dataCapabilities.mockResolvedValueOnce({})
    await userEvent.click(screen.getByRole('button', { name: '查看历史' }))
    await screen.findByText('当前服务尚未提供记录变更历史。')
    expect(api.getRecordHistory).not.toHaveBeenCalled()
  })
})
