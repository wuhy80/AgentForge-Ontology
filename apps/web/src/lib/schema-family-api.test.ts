import { afterEach, expect, it, vi } from 'vitest'
import { ApiClient, SchemaFamilyApiError } from './api'

afterEach(() => vi.unstubAllGlobals())
const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } })
it('继承族独立协议固定草稿和计划凭证，并独立读取失败恢复回执', async () => {
  const publication = { id: 'operation', rootId: 'root/id', tenantId: 't', status: 'prepare_failed', members: [] }
  const fetcher = vi.fn().mockResolvedValueOnce(json({ rootId: 'root/id', etag: 'plan', members: [] }))
    .mockResolvedValueOnce(json({ error: { code: 'prepare_failed', message: '准备失败' }, publication }, 503))
    .mockResolvedValueOnce(json(publication)).mockResolvedValueOnce(json({ ...publication, status: 'succeeded' }))
  vi.stubGlobal('fetch', fetcher)
  const api = new ApiClient(); api.setCSRFToken('csrf')
  await api.previewSchemaFamily('root/id', 'draft')
  try { await api.publishSchemaFamily('root/id', 'draft', 'plan'); expect.fail('应返回独立族恢复错误') } catch (cause) {
    expect(cause).toBeInstanceOf(SchemaFamilyApiError)
    expect(cause).toMatchObject({ publication: undefined, familyPublication: publication })
  }
  await api.getSchemaFamilyPublication('operation')
  await api.resumeSchemaFamilyPublication('operation', 'plan')
  expect(fetcher.mock.calls.map(([path]) => path)).toEqual(['/api/metadata/definitions/root%2Fid/family-preview', '/api/metadata/definitions/root%2Fid/family-publish', '/api/metadata/schema-family-publications/operation', '/api/metadata/schema-family-publications/operation/resume'])
  for (const index of [0, 1, 3]) expect(fetcher.mock.calls[index][1]).toMatchObject({ method: 'POST', headers: { 'X-CSRF-Token': 'csrf', 'If-Match': index === 3 ? '"plan"' : '"draft"' }, credentials: 'same-origin', redirect: 'error' })
  expect(JSON.parse(fetcher.mock.calls[1][1].body)).toEqual({ planETag: 'plan' })
  expect(fetcher.mock.calls[0][1].body).toBeUndefined()
  expect(fetcher.mock.calls[3][1].body).toBeUndefined()
})
it('按根模型和计划摘要只读定位原操作，保留同源会话并允许取消', async () => {
  const publication = { id: 'operation', rootId: 'root/id', planETag: 'plan&test', status: 'activation_pending' }
  const fetcher = vi.fn().mockResolvedValue(json(publication))
  vi.stubGlobal('fetch', fetcher)
  const api = new ApiClient()
  api.setCSRFToken('csrf')
  const { signal } = new AbortController()
  await expect(api.lookupSchemaFamilyPublication('root/id', 'plan&test', signal)).resolves.toEqual(publication)
  expect(fetcher).toHaveBeenCalledTimes(1)
  const [url, options] = fetcher.mock.calls[0]
  expect(url).toBe('/api/metadata/definitions/root%2Fid/family-publication?planETag=plan%26test')
  expect(options).toMatchObject({ method: 'GET', credentials: 'same-origin', redirect: 'error', cache: 'no-store', signal })
  expect(options.headers).toEqual({ Accept: 'application/json' })
  expect(options.body).toBeUndefined()
})
it.each([404, 409])('定位原操作失败时保留继承族错误且不重发发布请求 %s', async status => {
  const code = status === 409 ? 'schema_family_ambiguous' : 'not_found'
  const fetcher = vi.fn().mockResolvedValue(json({ error: { code, message: '未唯一匹配' } }, status))
  vi.stubGlobal('fetch', fetcher)
  const lookup = new ApiClient().lookupSchemaFamilyPublication('root', 'a'.repeat(64))
  await expect(lookup).rejects.toBeInstanceOf(SchemaFamilyApiError)
  await expect(lookup).rejects.toMatchObject({ status, code, familyPublication: undefined })
  expect(fetcher).toHaveBeenCalledTimes(1)
})
it('继承族错误不接纳普通单模型发布回执', async () => {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(json({ error: { code: 'failed', message: '失败' }, publication: { id: 'ordinary', definitionId: 'root' } }, 503)))
  await expect(new ApiClient().publishSchemaFamily('root', 'draft', 'plan')).rejects.toMatchObject({ familyPublication: undefined, publication: undefined })
})
it.each(['metadata-v1', 'alteration-v1', 'retirement-v1', 'removal-v1'])('更新类型 %s 从预览与状态原样保留，发布仍只提交固定计划摘要', async changeKind => {
  const result = { id: 'op', tenantId: 't', rootId: 'root', planETag: 'plan', etag: 'plan', changeKind, status: 'prepared', members: [{ definitionId: 'root', name: '设备', previousETag: 'old', etag: 'new', statements: changeKind === 'alteration-v1' ? ['ALTER TABLE root MODIFY COLUMN title TEXT'] : [] }] }
  const fetcher = vi.fn().mockImplementation(() => Promise.resolve(json(result)))
  vi.stubGlobal('fetch', fetcher)
  const api = new ApiClient()
  expect((await api.previewSchemaFamily('root', 'draft')).changeKind).toBe(changeKind)
  expect((await api.getSchemaFamilyPublication('op')).changeKind).toBe(changeKind)
  expect((await api.publishSchemaFamily('root', 'draft', 'plan')).changeKind).toBe(changeKind)
  expect(JSON.parse(fetcher.mock.lastCall![1].body)).toEqual({ planETag: 'plan' })
})
