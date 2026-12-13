import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { FulltextSearch } from './FulltextSearch'
import { ApiError, type ApiClient } from '../../lib/api'

afterEach(cleanup)

it('只展示可搜索模型，分页保持检索条件并安全渲染片段，失败清空旧结果', async () => {
  const api = {
    queryContext: vi.fn().mockResolvedValue({ models: [
      { schemaId: 'notes', name: '笔记', fields: [{ id: 'body', searchable: true }] },
      { schemaId: 'unindexed', name: '无索引', fields: [{ id: 'body' }] },
    ] }),
    search: vi.fn().mockResolvedValueOnce({ data: [{ schemaId: 'notes', schemaName: '笔记', id: 'one', fields: [{ fieldId: 'body', name: '正文', fragments: [{ text: '<script>danger</script>', match: false }, { text: '知识图谱', match: true }] }] }], hasMore: true, nextCursor: 'next' })
      .mockRejectedValueOnce(new ApiError(403, 'forbidden', '权限已改变')),
  }
  render(<FulltextSearch api={api as unknown as ApiClient} categoryId="category" />)
  await screen.findByLabelText('笔记')
  expect(screen.queryByLabelText('无索引')).toBeNull()
  fireEvent.change(screen.getByLabelText('关键词'), { target: { value: '知识图谱' } })
  fireEvent.click(screen.getByRole('button', { name: /^搜索$/ }))
  await screen.findByText('<script>danger</script>')
  expect(document.querySelector('script')).toBeNull()
  expect(screen.getByText('知识图谱').tagName).toBe('MARK')
  expect(api.search.mock.calls[0][0]).toMatchObject({ text: '知识图谱', schemaIds: ['notes'], categoryId: 'category' })
  fireEvent.click(screen.getByText('下一页'))
  await screen.findByRole('alert')
  expect(api.search.mock.calls[1][0].cursor).toBe('next')
  await waitFor(() => expect(screen.queryByText('<script>danger</script>')).toBeNull())
})
