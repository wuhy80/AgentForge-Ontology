import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ApiClient } from '../../lib/api'
import type { DefinitionRecord, ImportPreview } from '../../lib/types'
import { ImportFilePanel } from './ImportFilePanel'

afterEach(cleanup)
const schema: DefinitionRecord = { status: 'active', etag: 'digest', definition: { id: 'model', tenantId: 't', categoryId: 'c', groupId: 'g', kind: 'schema', name: '账单', schema: { mode: 'schema_2_db', storageLayout: 'single', properties: [] } } }
const preview: ImportPreview = { schemaId: 'model', schemaEtag: 'digest', sheetNames: ['账单'], sheetName: '账单', headers: ['标题', '所属客户'], fields: [{ id: 'title', name: '标题', dataType: 'string', required: true }], rows: [{ rowNumber: 2, cells: ['账单A', '重名客户'] }], issues: [] }
it('歧义阻止提交，修正后匹配稳定ID；更改数据使已核对计划失效', async () => {
  const onPrepared = vi.fn()
  const api = { schemaLinks: vi.fn().mockResolvedValue([{ linkRef: { id: 'link' }, storageMode: 'managed', name: '所属客户', direction: 'out', targetSchemaId: 'customer' }]), previewImportFile: vi.fn().mockResolvedValue(preview),
    queryContext: vi.fn().mockResolvedValue({ models: [{ fields: [{ id: 'name', name: '客户编码', dataType: 'string' }] }] }),
    matchImportValues: vi.fn().mockResolvedValueOnce({ matches: [{ index: 0, status: 'ambiguous' }] }).mockResolvedValueOnce({ matches: [{ index: 0, status: 'matched', id: 'customer-id' }] }) }
  render(<ImportFilePanel api={api as unknown as ApiClient} schema={schema} prefix="文件1" canLink disabled={false} onPrepared={onPrepared} />)
  await userEvent.upload(screen.getByLabelText('CSV 或 Excel 文件'), new File(['test'], '账单.xlsx'))
  await screen.findByRole('table', { name: '文件1 原始数据' })
  await userEvent.selectOptions(screen.getByLabelText('文件1 第2列用途'), 'link:link:out')
  await screen.findByRole('option', { name: '客户编码' })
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
