import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ApiError, type ApiClient } from '../../lib/api'
import type { DefinitionRecord, ImportPreview } from '../../lib/types'
import { ImportFilePanel } from './ImportFilePanel'

afterEach(cleanup)
const schema: DefinitionRecord = { status: 'active', etag: 'digest', definition: { id: 'model', tenantId: 't', categoryId: 'c', groupId: 'g', kind: 'schema', name: '账单', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [] } } }
const preview: ImportPreview = { schemaId: 'model', schemaEtag: 'digest', sheetNames: ['账单'], sheetName: '账单', headers: ['标题', '所属客户'], fields: [{ id: 'title', name: '标题', dataType: 'string', required: true }], rows: [{ rowNumber: 2, cells: ['账单A', '重名客户'] }], issues: [] }
it('歧义阻止提交，修正后匹配稳定ID；更改数据使已核对计划失效', async () => {
  const onPrepared = vi.fn()
  const api = { schemaLinks: vi.fn().mockResolvedValue([{ linkRef: { id: 'link' }, storageMode: 'managed', name: '所属客户', direction: 'out', targetSchemaId: 'customer' }]), previewImportFile: vi.fn().mockResolvedValue(preview),
    queryContext: vi.fn().mockResolvedValue({ models: [{ fields: [
      { id: 'name', name: '客户编码', dataType: 'string' },
      { id: 'derived', name: '计算编码', dataType: 'string', calculated: true },
      { id: 'retired', name: '旧编码', dataType: 'string', deprecated: true },
      { id: 'note', name: '备注', dataType: 'longtext' },
      { id: 'file', name: '附件', dataType: 'string', fileKind: 'file' },
    ] }] }),
    matchImportValues: vi.fn().mockResolvedValueOnce({ matches: [{ index: 0, status: 'ambiguous' }] }).mockResolvedValueOnce({ matches: [{ index: 0, status: 'matched', id: 'customer-id' }] }) }
  render(<ImportFilePanel api={api as unknown as ApiClient} schema={schema} prefix="文件1" canLink disabled={false} onPrepared={onPrepared} />)
  await userEvent.upload(screen.getByLabelText('CSV 或 Excel 文件'), new File(['test'], '账单.xlsx'))
  await screen.findByRole('table', { name: '文件1 原始数据' })
  await userEvent.selectOptions(screen.getByLabelText('文件1 第2列用途'), 'link:link:out')
  await screen.findByRole('option', { name: '客户编码' })
  expect(screen.queryByRole('option', { name: /计算编码|旧编码|备注|附件/ })).toBeNull()
  await userEvent.selectOptions(screen.getByLabelText('文件1 第2列匹配字段'), 'name')
  await userEvent.click(screen.getByRole('button', { name: '核对字段与关联' }))
  await screen.findByText(/匹配到多个/)
  expect(onPrepared.mock.lastCall?.[0]).toBeUndefined()
  const cell = screen.getByLabelText('文件1 第2行第2列')
  await userEvent.clear(cell); await userEvent.type(cell, 'CUSTOMER-A')
  await userEvent.click(screen.getByRole('button', { name: '核对字段与关联' }))
  await screen.findByText(/字段与关联已核对/)
  expect(screen.getByRole('table', { name: '文件1 关联核对' }).textContent).toContain('customer-id')
  expect(onPrepared.mock.lastCall?.[0].links[0][0]).toMatchObject({ source: { clientKey: '文件1-row-2' }, target: { id: 'customer-id' } })
  await userEvent.type(cell, 'x')
  await waitFor(() => expect(onPrepared.mock.lastCall?.[0]).toBeUndefined())
  expect(screen.queryByRole('table', { name: '文件1 关联核对' })).toBeNull()
})

it('公式位置问题保留到更换文件，编辑预览不能消除文件级阻断', async () => {
  const api = { previewImportFile: vi.fn().mockResolvedValue({ ...preview, issues: [{ rowNumber: 2, column: 2, code: 'formula', message: '公式单元格请另存为值' }] }) }
  const onPrepared = vi.fn()
  render(<ImportFilePanel api={api as unknown as ApiClient} schema={schema} prefix="文件1" canLink={false} disabled={false} onPrepared={onPrepared} />)
  await userEvent.upload(screen.getByLabelText('CSV 或 Excel 文件'), new File(['test'], '账单.xlsx'))
  await screen.findByText(/公式单元格请另存为值/)
  await userEvent.type(screen.getByLabelText('文件1 第2行第2列'), '值')
  expect(screen.getByText(/公式单元格请另存为值/)).toBeTruthy()
  expect((screen.getByRole('button', { name: '核对字段与关联' }) as HTMLButtonElement).disabled).toBe(true)
  expect(onPrepared.mock.lastCall?.[0]).toBeUndefined()
})

it('空首页可按原名预览，切换失败清除计划但保留目录，更换文件清除目录', async () => {
  const book = { ...preview, sheetNames: ['首页', '账单'] }
  const empty = new ApiError(422, 'import_empty', '缺少数据行')
  const api = { previewImportFile: vi.fn().mockRejectedValueOnce(empty).mockResolvedValueOnce(book)
    .mockRejectedValueOnce(empty).mockResolvedValueOnce(book).mockRejectedValueOnce(new ApiError(403, 'forbidden', '无权限')) }
  const onPrepared = vi.fn()
  render(<ImportFilePanel api={api as unknown as ApiClient} schema={schema} prefix="文件1" canLink={false} disabled={false} onPrepared={onPrepared} />)
  const input = screen.getByLabelText('CSV 或 Excel 文件')
  const file = new File(['test'], '账单.xlsx')
  await userEvent.upload(input, file)
  await userEvent.type(await screen.findByLabelText('指定工作表名称'), '账单')
  await userEvent.click(screen.getByRole('button', { name: '预览指定工作表' }))
  expect(api.previewImportFile).toHaveBeenLastCalledWith('model', 'digest', file, '账单', expect.anything())
  await userEvent.selectOptions(await screen.findByLabelText('文件1 第2列用途'), 'ignore')
  await userEvent.click(screen.getByRole('button', { name: '核对字段与关联' }))
  expect(onPrepared.mock.lastCall?.[0]).toBeDefined()
  await userEvent.selectOptions(screen.getByLabelText('工作表'), '首页')
  await screen.findByText('缺少数据行')
  expect(onPrepared.mock.lastCall?.[0]).toBeUndefined()
  expect(screen.queryByRole('table')).toBeNull()
  await userEvent.selectOptions(screen.getByLabelText('工作表'), '账单')
  await screen.findByRole('table')
  expect(onPrepared.mock.lastCall?.[0]).toBeUndefined()
  await userEvent.upload(input, new File(['other'], '其他.xlsx'))
  await screen.findByText('无权限')
  expect(screen.queryByLabelText('工作表')).toBeNull()
  expect(screen.queryByLabelText('指定工作表名称')).toBeNull()
})

it('显式选择与返回工作表不符时禁止核对', async () => {
  const api = { previewImportFile: vi.fn().mockResolvedValue({ ...preview, sheetNames: ['账单', '归档'] }) }
  render(<ImportFilePanel api={api as unknown as ApiClient} schema={schema} prefix="文件1" canLink={false} disabled={false} onPrepared={vi.fn()} />)
  await userEvent.upload(screen.getByLabelText('CSV 或 Excel 文件'), new File(['test'], '账单.xlsx'))
  await userEvent.selectOptions(await screen.findByLabelText('工作表'), '归档')
  await screen.findByText(/工作表名称不一致/)
  expect(screen.queryByRole('button', { name: '核对字段与关联' })).toBeNull()
})
