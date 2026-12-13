import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ApiClient } from '../../lib/api'
import type { DefinitionRecord } from '../../lib/types'
import { ConcreteRecordView } from './ConcreteRecordView'

afterEach(cleanup)
it('继承查询按具体模型读写，目录外子类型使用受授权业务目录', async () => {
  const root: DefinitionRecord = { status: 'active', etag: 'root', definition: { id: 'root', tenantId: 't', categoryId: 'c', groupId: 'g', kind: 'schema', name: '设备', schema: { abstract: true, mode: 'schema_2_db', storageLayout: 'single', properties: [] } } }
  const getInstance = vi.fn().mockResolvedValue({ schemaId: 'motor', id: 'same-id', etag: 'etag', values: { code: 'M1' } })
  const patchInstance = vi.fn().mockResolvedValue({ schemaId: 'motor', id: 'same-id', etag: 'next', values: { code: 'M2' } })
  const api = { queryContext: vi.fn().mockResolvedValue({ models: [{ schemaId: 'motor', name: '电机', categoryId: 'c', fields: [{ id: 'code', name: '编码', dataType: 'string' }] }] }), getInstance, patchInstance,
    writeCapabilities: vi.fn().mockResolvedValue({ schemaId: 'motor', operations: [{ name: 'update', allowed: true, writeFields: ['code'] }] }) }
  render(<ConcreteRecordView api={api as unknown as ApiClient} schemaId="motor" instanceId="same-id" schemas={[root]} root={root} onClose={vi.fn()} onChanged={vi.fn()} onForbidden={vi.fn()} />)
  await screen.findByText('M1')
  expect(getInstance).toHaveBeenCalledWith('motor', 'same-id', expect.any(AbortSignal))
  await userEvent.click(await screen.findByRole('button', { name: '编辑实例' }))
  await userEvent.selectOptions(screen.getByLabelText('编码的写入方式'), 'value')
  await userEvent.clear(screen.getByLabelText('编码', { exact: true })); await userEvent.type(screen.getByLabelText('编码', { exact: true }), 'M2')
  await userEvent.click(screen.getByRole('button', { name: '保存修改' }))
  await waitFor(() => expect(patchInstance).toHaveBeenCalledWith('motor', 'same-id', { code: 'M2' }, 'etag'))
})
