import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import type { ApiClient } from '../../lib/api'
import { KnowledgeSearch } from './KnowledgeSearch'

function fixture(available = true) {
  const hit = { id: 'evidence', schemaId: 'notes', schemaName: '资料', recordId: 'row', recordEtag: 'etag', fieldId: 'body', fieldName: '正文', chunkIndex: 0, text: '车辆应定期检查轮胎并更换机油。', score: .6 }
  const api = { dataCapabilities: vi.fn().mockResolvedValue({ semanticSearch: available, knowledgeAnswers: available }), queryContext: vi.fn().mockResolvedValue({ models: [{ schemaId: 'notes', name: '资料', fields: [{ id: 'body', name: '正文', searchable: true }] }] }), semanticSearch: vi.fn().mockResolvedValue({ data: [hit], mode: 'hybrid', hasMore: false }), askKnowledge: vi.fn().mockResolvedValue({ answer: '应检查轮胎并更换机油。', citations: [hit], insufficient: false }) }
  return { api, hit }
}
describe('语义与知识问答', () => {
  it('显式运行混合检索和知识问答，按实际来源显示引用', async () => {
    const { api } = fixture(), user = userEvent.setup()
    render(<KnowledgeSearch api={api as unknown as ApiClient} categoryId="knowledge" onKeyword={() => {}} />)
    await screen.findByLabelText('资料')
    await user.type(screen.getByLabelText('问题或检索内容'), '如何保养汽车')
    await user.click(screen.getByRole('button', { name: '检索原文' }))
    await screen.findByRole('region', { name: '语义检索结果' })
    expect(api.semanticSearch).toHaveBeenCalledWith({ text: '如何保养汽车', schemaIds: ['notes'], categoryId: 'knowledge', mode: 'hybrid', limit: 20 }, expect.any(AbortSignal))
    await user.click(screen.getByRole('button', { name: '根据资料回答' }))
    await screen.findByRole('region', { name: '知识问答结果' })
    expect(screen.getByRole('region', { name: '知识问答结果' }).textContent).toContain('车辆应定期检查轮胎')
    expect(api.askKnowledge).toHaveBeenCalledTimes(1)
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
