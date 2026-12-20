import { webcrypto } from 'node:crypto'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'
import { ApiClient, ApiError } from '../../lib/api'
import type { DefinitionRecord, ImportPreview } from '../../lib/types'
import { CSVImportDialog } from './CSVImportDialog'

afterEach(() => { vi.unstubAllGlobals() })

const schema: DefinitionRecord = { status: 'active', etag: 'model-etag', definition: {
  id: 'model', tenantId: 'tenant', categoryId: 'category', groupId: 'group', kind: 'schema', name: '账单',
  schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [] },
} }
const preview: ImportPreview = {
  schemaId: 'model', schemaEtag: schema.etag, sheetNames: ['账单'], sheetName: '账单', issues: [],
  headers: ['标题', '客户'], fields: [{ id: 'title', name: '标题', dataType: 'string', required: true }],
  rows: [{ rowNumber: 2, cells: ['修正后的账单', '客户甲'] }],
}

function openDialog(repair = false) {
  vi.stubGlobal('crypto', webcrypto)
  const intents = new Map<string, string>()
  const api = new ApiClient()
  const jobs = repair ? [{ id: 'job', schemaId: 'model', status: 'failed', completedChunks: 0, totalChunks: 1,
    error: { code: 'constraint_conflict', message: '唯一性冲突' } }] : []
  const list = vi.spyOn(api, 'listCSVImports').mockResolvedValue(jobs)
  vi.spyOn(api, 'getCSVImportRepair').mockResolvedValue({
    schemaId: 'model', schemaEtag: schema.etag, revision: 3, clientKeys: ['original'],
    links: [{ linkId: 'link', clientKey: 'old-link', source: { clientKey: 'original' }, target: { id: 'old-target' } }],
  })
  vi.spyOn(api, 'previewImportFile').mockResolvedValue(preview)
  const match = vi.spyOn(api, 'matchImportValues').mockResolvedValue({
    schemaId: 'customer', fieldId: 'code', matches: [{ index: 0, status: 'matched', id: 'new-target' }],
  })
  const create = vi.spyOn(api, 'createCSVImport').mockResolvedValue({ id: 'job', status: 'queued' })
  // Exercise the actual repair request serialization, including omitted vs. empty links.
  const fetcher = vi.fn(async (url: string, options: RequestInit) => {
    if (url.endsWith('/capabilities')) return Response.json({ importPreview: ['csv', 'xlsx'], importMatches: true, csvImportLinks: true })
    if (url.endsWith('/links')) return Response.json({ data: [
      { linkRef: { id: 'link' }, name: '所属客户', storageMode: 'managed', direction: 'out', targetSchemaId: 'customer' },
    ] })
    if (url.includes('/query/context?')) return Response.json({ models: [
      { schemaId: 'customer', fields: [{ id: 'code', name: '客户编码', dataType: 'string' }] },
    ] })
    if (url.endsWith('/job/failed-chunk') && options.method === 'PUT') return Response.json({ id: 'job', status: 'queued' })
    throw new Error('未预期的请求 ' + url)
  })
  vi.stubGlobal('fetch', fetcher)
  render(<CSVImportDialog api={api} schema={schema} schemas={[]} allowCreate intents={intents} onClose={() => {}} />)
  return { intents, list, match, create, fetcher, user: userEvent.setup() }
}

async function prepare(user: ReturnType<typeof userEvent.setup>, mode: 'ignore' | 'clear' | 'match' = 'match') {
  await user.upload(await screen.findByLabelText('CSV 或 Excel 文件'), new File(['test'], '账单.xlsx'))
  const column = await screen.findByLabelText('文件1 第2列用途')
  if (mode === 'ignore') await user.selectOptions(column, 'ignore')
  else {
    await within(column).findByRole('option', { name: '所属客户' })
    await user.selectOptions(column, 'link:link:out')
    await screen.findByRole('option', { name: '客户编码' })
    await user.selectOptions(screen.getByLabelText('文件1 第2列匹配字段'), 'code')
    if (mode === 'clear') await user.clear(screen.getByLabelText('文件1 第2行第2列'))
  }
  await user.click(screen.getByRole('button', { name: '核对字段与关联' }))
  await screen.findByText(/字段与关联已核对/)
}

it.each(['ignore', 'clear', 'match'] as const)('修正失败块按映射意图保留、清空或替换关系（%s）', async mode => {
  const { user, fetcher, match } = openDialog(true)
  await user.click(await screen.findByRole('button', { name: '修正失败块' }))
  await screen.findByText(/本块含 1 条待创建关联/)
  await prepare(user, mode)
  expect(!!screen.queryByText(/提交修正将清除本块的 1 条待建关联/)).toBe(mode === 'clear')
  await user.click(screen.getByRole('button', { name: '提交修正并继续' }))
  await screen.findByRole('button', { name: '开始导入' })
  const put = fetcher.mock.calls.find(([, options]) => options.method === 'PUT')!
  expect(put[0]).toBe('/api/data/csv-imports/job/failed-chunk')
  const body = JSON.parse(put[1].body as string)
  expect(body).toMatchObject({ revision: 3, chunk: [{ clientKey: 'original' }] })
  if (mode === 'ignore') expect(body).not.toHaveProperty('links')
  if (mode === 'clear') expect(body.links).toEqual([])
  if (mode === 'match') expect(body.links).toMatchObject([{ source: { clientKey: 'original' }, target: { id: 'new-target' } }])
  expect(match).toHaveBeenCalledTimes(mode === 'match' ? 1 : 0)
})

function expectReset() {
  expect(screen.getByLabelText<HTMLInputElement>('CSV 或 Excel 文件').files).toHaveLength(0)
  expect(screen.queryByText(/字段与关联已核对/)).toBeNull()
  expect(screen.queryByRole('table', { name: '文件1 原始数据' })).toBeNull()
  expect(screen.queryByRole('table', { name: '文件1 关联核对' })).toBeNull()
  expect(screen.getByRole<HTMLButtonElement>('button', { name: '开始导入' }).disabled).toBe(true)
}

it('首次受理后清空文件及已核对计划，刷新任务列表不清空正在核对的内容', async () => {
  const { user, list, intents } = openDialog()
  await prepare(user)
  await user.click(screen.getByRole('button', { name: '刷新任务' }))
  expect(screen.getByRole('table', { name: '文件1 关联核对' })).toBeTruthy()
  await user.click(screen.getByRole('button', { name: '开始导入' }))
  await waitFor(() => expect(list).toHaveBeenCalledTimes(3))
  expectReset()
  expect(intents.size).toBe(0)
})

it('明确拒绝释放最后一个名额，其他未确认请求仍可保留', async () => {
  const { user, intents, create } = openDialog()
  for (let i = 0; i < 15; i++) intents.set('pending-' + i, 'key-' + i)
  const prior = new Map(intents)
  create.mockRejectedValueOnce(new ApiError(429, 'csv_import_limit', '任务已满'))
    .mockRejectedValueOnce(new ApiError(422, 'invalid_import_links', '关联计划无效'))
  await prepare(user)
  await user.click(screen.getByRole('button', { name: '开始导入' }))
  await screen.findByText('任务已满')
  expect(intents).toEqual(prior)
  await user.type(screen.getByLabelText('文件1 第2行第1列'), '2')
  await user.click(screen.getByRole('button', { name: '核对字段与关联' }))
  await user.click(screen.getByRole('button', { name: '开始导入' }))
  await screen.findByText('关联计划无效')
  expect(intents).toEqual(prior)
  expect(create).toHaveBeenCalledTimes(2)
})

it('断网、超时和服务异常后始终重放同一提交，受理后清空文件与回执身份', async () => {
  const { user, intents, create, match, list } = openDialog()
  create.mockRejectedValueOnce(new ApiError(0, 'network_error', '断网'))
    .mockRejectedValueOnce(new ApiError(408, 'timeout', '超时'))
    .mockRejectedValueOnce(new ApiError(499, 'client_closed', '连接关闭'))
    .mockRejectedValueOnce(new ApiError(503, 'unavailable', '服务异常'))
  await prepare(user)
  await user.click(screen.getByRole('button', { name: '开始导入' }))
  for (const message of ['断网', '超时', '连接关闭', '服务异常']) {
    await screen.findByText(message)
    expect([...intents.values()]).toEqual([create.mock.calls[0][3]])
    expect(screen.getByLabelText<HTMLInputElement>('CSV 或 Excel 文件').disabled).toBe(true)
    await user.click(screen.getByRole('button', { name: '重试原提交' }))
  }
  await waitFor(() => expect(list).toHaveBeenCalledTimes(2))
  expect(create).toHaveBeenCalledTimes(5)
  for (const call of create.mock.calls.slice(1)) expect(call).toEqual(create.mock.calls[0])
  expect(match).toHaveBeenCalledTimes(1)
  expect(intents.size).toBe(0)
  expectReset()
})

it.each([
  new ApiError(429, 'csv_import_limit', '任务已满'),
  new ApiError(409, 'invalid_import_schema', '模型已变更'),
])('原请求回执未知后，重试遇权限拒绝保留原键，确认未入库才释放（$code）', async rejection => {
  const { user, intents, create } = openDialog()
  create.mockRejectedValueOnce(new Error('未收到回执'))
    .mockRejectedValueOnce(new ApiError(403, 'browser_session_required', '需要登录会话'))
    .mockRejectedValueOnce(rejection)
  await prepare(user)
  await user.click(screen.getByRole('button', { name: '开始导入' }))
  await user.click(await screen.findByRole('button', { name: '重试原提交' }))
  await screen.findByText('需要登录会话')
  expect([...intents.values()]).toEqual([create.mock.calls[0][3]])
  await user.click(screen.getByRole('button', { name: '开始导入' }))
  await screen.findByText(rejection.message)
  expect(create.mock.calls[2]).toEqual(create.mock.calls[0])
  expect(intents.size).toBe(0)
})
