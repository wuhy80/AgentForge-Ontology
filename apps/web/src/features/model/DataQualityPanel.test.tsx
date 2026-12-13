import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ApiError, type ApiClient } from '../../lib/api'
import type { DataQualityCheckResult } from '../../lib/types'
import { DataQualityPanel } from './DataQualityPanel'

afterEach(cleanup)
const catalog = { schemaId: 'schema', rules: [{ id: 'rule', name: '金额非负', kind: 'assertion' as const, condition: { op: 'gte', field: 'amount', value: '0.000' } }], fields: [{ id: 'amount', name: '金额', dataType: 'decimal' as const, precision: 24, scale: 3 }] }
const empty: DataQualityCheckResult = { ...catalog, data: [], checked: 50, hasMore: true, nextCursor: 'next' }
function fixture() {
  return { dataCapabilities: vi.fn().mockResolvedValue({ dataQuality: true }), getDataQuality: vi.fn().mockResolvedValue(catalog),
    checkDataQuality: vi.fn().mockResolvedValue(empty) }
}
it('只在活动页加载，空批次仍能继续并保持规则与游标', async () => {
  const api = fixture()
  const props = { api: api as unknown as ApiClient, schemaId: 'schema', hasCurrent: true, draft: false }
  const view = render(<DataQualityPanel {...props} active={false} />)
  expect(api.dataCapabilities).not.toHaveBeenCalled()
  view.rerender(<DataQualityPanel {...props} active />)
  await screen.findByLabelText('金额非负')
  await userEvent.click(screen.getByRole('button', { name: '开始检查' }))
  await screen.findByText(/仍有记录尚未检查/)
  api.checkDataQuality.mockResolvedValueOnce({ ...catalog, checked: 1, hasMore: false, data: [{ instance: { id: 'row', schemaId: 'schema', values: { amount: '-9007199254740993.001' } }, ruleIds: ['rule'] }] })
  await userEvent.click(screen.getByRole('button', { name: '继续检查' }))
  await screen.findByText('-9007199254740993.001')
  expect(api.checkDataQuality).toHaveBeenLastCalledWith('schema', { ruleIds: ['rule'], limit: 50, cursor: 'next' }, expect.any(AbortSignal))
  expect(screen.getByRole('table', { name: '数据质量异常' })).toBeTruthy()
})
it('撤权清空旧异常，重新读取规则后才允许再次检查', async () => {
  const api = fixture()
  api.checkDataQuality.mockResolvedValueOnce({ ...empty, data: [{ instance: { id: 'row', schemaId: 'schema', values: { amount: '-1.000' } }, ruleIds: ['rule'] }] })
  render(<DataQualityPanel api={api as unknown as ApiClient} schemaId="schema" active hasCurrent draft={false} />)
  await screen.findByLabelText('金额非负')
  await userEvent.click(screen.getByRole('button', { name: '开始检查' }))
  await screen.findByText('-1.000')
  api.checkDataQuality.mockRejectedValueOnce(new ApiError(403, 'forbidden', '权限已变更'))
  await userEvent.click(screen.getByRole('button', { name: '继续检查' }))
  await screen.findByRole('alert')
  await waitFor(() => expect(screen.queryByRole('table', { name: '数据质量异常' })).toBeNull())
  expect(screen.queryByRole('button', { name: '开始检查' })).toBeNull()
})
it('旧服务不发送质量接口请求', async () => {
  const api = fixture(); api.dataCapabilities.mockResolvedValueOnce({})
  render(<DataQualityPanel api={api as unknown as ApiClient} schemaId="schema" active hasCurrent draft={false} />)
  await screen.findByText('当前 Data 服务尚未提供数据质量检查。')
  expect(api.getDataQuality).not.toHaveBeenCalled()
})
