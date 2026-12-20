import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import type { ApiClient } from '../../lib/api'
import { KnowledgeSearch } from './KnowledgeSearch'

const body = { id: 'body', name: '正文', dataType: 'text', searchable: true }
const notes = { schemaId: 'notes', name: '资料', fields: [{ ...body, semanticSearchable: true }] }
const external = { schemaId: 'external', name: '外部资料', fields: [{ ...body, semanticSearchable: false }] }
const legacy = { schemaId: 'legacy', name: '旧目录资料', fields: [body] }

function fixture(available = true) {
  const hit = { id: 'evidence', schemaId: 'notes', schemaName: '资料', recordId: 'row', recordEtag: 'etag', fieldId: 'body', fieldName: '正文', chunkIndex: 0, text: '车辆应定期检查轮胎并更换机油。', score: .6 }
  const api = {
    dataCapabilities: vi.fn().mockResolvedValue({ semanticSearch: available, knowledgeAnswers: available }),
    queryContext: vi.fn().mockResolvedValue({ models: [notes] }),
    semanticSearch: vi.fn().mockResolvedValue({ data: [hit], mode: 'hybrid', hasMore: false }),
    askKnowledge: vi.fn().mockResolvedValue({ answer: '应检查轮胎并更换机油。', citations: [hit], insufficient: false }),
    getInstance: vi.fn().mockResolvedValue({ id: 'row', schemaId: 'notes', etag: 'current', values: { body: '当前保养说明' } }),
    writeCapabilities: vi.fn().mockResolvedValue({ schemaId: 'notes', operations: [] }),
  }
  return { api, hit }
}
describe('语义与知识问答', () => {
  it('混合目录仅预选同一字段支持全文与语义的模型，检索和问答共用范围并打开当前来源', async () => {
    const { api } = fixture(), user = userEvent.setup()
    const split = { schemaId: 'split', name: '标记分属不同字段', fields: [
      body, { id: 'title', name: '标题', dataType: 'text', searchable: false, semanticSearchable: true },
    ] }
    api.queryContext.mockResolvedValueOnce({ models: [external, notes, legacy, split] })
    render(<KnowledgeSearch api={api as unknown as ApiClient} categoryId="knowledge" onKeyword={() => {}} />)
    expect((await screen.findByLabelText<HTMLInputElement>('资料')).checked).toBe(true)
    expect(screen.getAllByRole('checkbox')).toHaveLength(1)
    await user.type(screen.getByLabelText('问题或检索内容'), '如何保养汽车')
    await user.click(screen.getByRole('button', { name: '检索原文' }))
    await screen.findByRole('region', { name: '语义检索结果' })
    const input = { text: '如何保养汽车', schemaIds: ['notes'], categoryId: 'knowledge', mode: 'hybrid', limit: 20 }
    expect(api.semanticSearch).toHaveBeenCalledWith(input, expect.any(AbortSignal))
    await user.click(screen.getByRole('button', { name: '根据资料回答' }))
    await screen.findByRole('region', { name: '知识问答结果' })
    expect(screen.getByRole('region', { name: '知识问答结果' }).textContent).toContain('车辆应定期检查轮胎')
    expect(api.askKnowledge).toHaveBeenCalledWith(input, expect.any(AbortSignal))
    await user.click(screen.getByRole('button', { name: '打开当前来源记录' }))
    await screen.findByText('当前保养说明')
    expect(api.queryContext).toHaveBeenLastCalledWith({ schemaId: 'notes', limit: 1 }, expect.any(AbortSignal))
    expect(api.getInstance).toHaveBeenCalledWith('notes', 'row', expect.any(AbortSignal))
  })
  it('首屏无可选项仍能翻页，续页只追加支持语义的模型并保留手动选择', async () => {
    const { api, hit } = fixture(), user = userEvent.setup()
    api.queryContext
      .mockResolvedValueOnce({ models: [external], nextCursor: 'second' })
      .mockResolvedValueOnce({ models: [legacy, notes], nextCursor: 'third' })
      .mockResolvedValueOnce({ models: [{ ...notes, schemaId: 'manual', name: '手册' }] })
    api.semanticSearch.mockResolvedValue({ data: [hit], mode: 'semantic', hasMore: false })
    render(<KnowledgeSearch api={api as unknown as ApiClient} categoryId="knowledge" onKeyword={() => {}} />)
    await screen.findByText(/请加载更多模型/)
    expect(screen.queryByRole('checkbox')).toBeNull()
    await user.click(screen.getByRole('button', { name: '加载更多模型' }))
    await user.click(await screen.findByLabelText('资料'))
    expect(api.queryContext).toHaveBeenLastCalledWith({ categoryId: 'knowledge', cursor: 'second', limit: 50 }, expect.any(AbortSignal))
    await user.click(screen.getByRole('button', { name: '加载更多模型' }))
    expect((await screen.findByLabelText<HTMLInputElement>('手册')).checked).toBe(false)
    expect(screen.getAllByRole('checkbox')).toHaveLength(2)
    expect(screen.queryByRole('button', { name: '加载更多模型' })).toBeNull()
    await user.selectOptions(screen.getByLabelText('检索模式'), 'semantic')
    await user.type(screen.getByLabelText('问题或检索内容'), '汽车保养')
    await user.click(screen.getByRole('button', { name: '检索原文' }))
    await screen.findByRole('region', { name: '语义检索结果' })
    expect(api.semanticSearch).toHaveBeenCalledWith(expect.objectContaining({ schemaIds: ['notes'], mode: 'semantic' }), expect.any(AbortSignal))
  })
  it.each([external, legacy])('仅有「$name」时禁用语义检索和问答，允许主动切回关键词', async model => {
    const { api } = fixture(), user = userEvent.setup(), keyword = vi.fn()
    api.queryContext.mockResolvedValue({ models: [model] })
    render(<KnowledgeSearch api={api as unknown as ApiClient} categoryId="knowledge" onKeyword={keyword} />)
    await screen.findByText(/当前目录没有支持语义检索的模型/)
    expect(screen.queryByRole('checkbox')).toBeNull()
    await user.type(screen.getByLabelText('问题或检索内容'), '汽车保养{Enter}')
    expect(screen.getByRole<HTMLButtonElement>('button', { name: '检索原文' }).disabled).toBe(true)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: '根据资料回答' }).disabled).toBe(true)
    expect(api.semanticSearch).not.toHaveBeenCalled()
    expect(api.askKnowledge).not.toHaveBeenCalled()
    expect(keyword).not.toHaveBeenCalled()
    await user.click(screen.getByRole('button', { name: '切回关键词检索' }))
    expect(keyword).toHaveBeenCalledTimes(1)
  })
  it('模型未配置与请求失败均不伪装成关键词或成功回答', async () => {
    const { api } = fixture(false), user = userEvent.setup(), keyword = vi.fn()
    render(<KnowledgeSearch api={api as unknown as ApiClient} categoryId="knowledge" onKeyword={keyword} />)
    await screen.findByText('语义模型尚未配置，仍可切回关键词检索。')
    await user.type(screen.getByLabelText('问题或检索内容'), '如何保养汽车')
    expect((screen.getByRole('button', { name: '检索原文' }) as HTMLButtonElement).disabled).toBe(true)
    await user.click(screen.getByRole('button', { name: '切回关键词检索' }))
    expect(keyword).toHaveBeenCalledTimes(1); expect(api.semanticSearch).not.toHaveBeenCalled()
  })
  it('拒绝没有来源的回答，编辑问题会清理旧结果', async () => {
    const { api } = fixture(), user = userEvent.setup()
    api.askKnowledge.mockResolvedValue({ answer: '凭空答案', citations: [], insufficient: false })
    render(<KnowledgeSearch api={api as unknown as ApiClient} categoryId="knowledge" onKeyword={() => {}} />)
    await screen.findByLabelText('资料')
    await user.type(screen.getByLabelText('问题或检索内容'), '如何保养汽车')
    await user.click(screen.getByRole('button', { name: '根据资料回答' }))
    await screen.findByRole('alert')
    expect(screen.queryByText('凭空答案')).toBeNull()
    await user.click(screen.getByRole('button', { name: '检索原文' }))
    await screen.findByRole('region', { name: '语义检索结果' })
    await user.type(screen.getByLabelText('问题或检索内容'), '变化')
    await waitFor(() => expect(screen.queryByRole('region', { name: '语义检索结果' })).toBeNull())
  })
})
