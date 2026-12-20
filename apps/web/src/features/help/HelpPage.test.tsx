import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import type { ApiClient } from '../../lib/api'
import { HelpPage } from './HelpPage'
import { checkedAnswer, helpCatalog, helpSearch } from './catalog'
import type { HelpAnswer } from '../../lib/help'

function fixture() {
  const article = helpCatalog.articles.find(article => article.id === 'history')!
  const section = article.sections.find(section => section.id === 'restore')!
  const source = { id: `${article.id}#${section.id}`, articleId: article.id, sectionId: section.id, title: `${article.title} · ${section.title}`, text: section.text, digest: 'digest' }
  const answer: HelpAnswer = { revision: helpCatalog.revision, status: 'answered', passages: [{ sourceId: source.id, quote: section.text.slice(0, 40) }], sources: [source], suggestions: [source] }
  const api = { helpStatus: vi.fn().mockResolvedValue({ revision: helpCatalog.revision, aiAvailable: true }), askHelp: vi.fn().mockResolvedValue(answer) }
  return { api, answer }
}

describe('帮助中心', () => {
  it('搜索任务和小节，支持失效主题与可访问的配图放大', async () => {
    const { api } = fixture(), user = userEvent.setup()
    const view = render(<HelpPage api={api as unknown as ApiClient} route="help/getting-started" />)
    await screen.findByRole('heading', { name: '从登录到第一条记录', level: 2 })
    await user.click(screen.getByRole('button', { name: /^放大：/ }))
    expect(screen.getByRole('dialog', { name: '查看帮助配图' })).not.toBeNull()
    await user.keyboard('{Escape}')
    await user.type(screen.getByLabelText('搜索帮助文档'), '恢复删除记录')
    expect(screen.getByRole('article', { name: '帮助搜索结果' }).textContent).toContain('选择恢复字段')
    expect(api.askHelp).not.toHaveBeenCalled()
    view.rerender(<HelpPage api={api as unknown as ApiClient} route="help/missing" />)
    expect(screen.getByRole('heading', { name: '未找到帮助主题' })).not.toBeNull()
  })
  it('只发送主动问题与目录修订，并展示可核对原文引用', async () => {
    const { api } = fixture(), user = userEvent.setup()
    render(<HelpPage api={api as unknown as ApiClient} route="help/history/restore" />)
    await waitFor(() => expect((screen.getByRole('button', { name: '询问帮助AI' }) as HTMLButtonElement).disabled).toBe(true))
    await user.type(screen.getByLabelText('你想完成什么操作？'), '如何恢复记录？')
    await user.click(screen.getByRole('button', { name: '询问帮助AI' }))
    await screen.findByText('可参考以下帮助原文')
    expect(api.askHelp).toHaveBeenCalledWith('如何恢复记录？', helpCatalog.revision, expect.any(AbortSignal))
    expect(screen.getAllByRole('link', { name: /查看变更与恢复记录 · 选择恢复字段/ })[0].getAttribute('href')).toBe('#help/history/restore')
  })
  it('未配置或服务失败时仍可普通搜索，拒绝伪造来源', async () => {
    const { api, answer } = fixture(), user = userEvent.setup()
    api.helpStatus.mockResolvedValue({ revision: helpCatalog.revision, aiAvailable: false })
    render(<HelpPage api={api as unknown as ApiClient} route="help/history" />)
    await screen.findByText('帮助AI尚未配置，普通搜索可直接使用。')
    await user.type(screen.getByLabelText('搜索帮助文档'), '导入Excel')
    expect(screen.getByRole('article', { name: '帮助搜索结果' }).textContent).toContain('准备与预览文件')
    expect(() => checkedAnswer({ ...answer, passages: [{ sourceId: 'https://evil.test', quote: '伪造业务指令不能显示' }] })).toThrow('原文依据')
    expect(() => checkedAnswer({ ...answer, revision: 'old' })).toThrow('修订不匹配')
  })
  it('切换会话后清除问题与答案并忽略旧会话迟到响应', async () => {
    const first = fixture(), next = fixture(), user = userEvent.setup()
    let resolve: (value: HelpAnswer) => void = () => {}
    first.api.askHelp.mockReturnValue(new Promise<HelpAnswer>(done => { resolve = done }))
    const view = render(<HelpPage api={first.api as unknown as ApiClient} route="help/history" />)
    await user.type(screen.getByLabelText('你想完成什么操作？'), '恢复记录')
    await user.click(screen.getByRole('button', { name: '询问帮助AI' }))
    await waitFor(() => expect(first.api.askHelp).toHaveBeenCalled())
    view.rerender(<HelpPage api={next.api as unknown as ApiClient} route="help/history" />)
    resolve(first.answer)
    await waitFor(() => expect((screen.getByLabelText('你想完成什么操作？') as HTMLTextAreaElement).value).toBe(''))
    expect(screen.queryByText('可参考以下帮助原文')).toBeNull()
  })
  it('将恢复、导入、权限与MCP问题定位到真实帮助内容', () => {
    for (const query of ['如何恢复删除记录', '怎么导入Excel', '继承字段退役', '权限403', 'MCP连接']) expect(helpSearch(query).length).toBeGreaterThan(0)
  })
  it('用表头和行标题对照不同进程的实测延迟', async () => {
    const { api } = fixture()
    render(<HelpPage api={api as unknown as ApiClient} route="help/performance/data-skewed" />)
    const table = await screen.findByRole('table', { name: '万行热点短测' })
    expect(table.querySelectorAll('th[scope="col"]')).toHaveLength(5)
    const hot = [...table.querySelectorAll('th[scope="row"]')].find(item => item.textContent === '热点关系全程')
    expect([...hot!.closest('tr')!.cells].map(cell => cell.textContent)).toEqual(['热点关系全程', '4', '271/271', '257/257', '251/251'])
    expect(table.parentElement?.tabIndex).toBe(0)
  })

  it('通过指标和负载名称找到性能基线', () => {
    for (const query of ['性能指标', 'P99', '每秒场景数', '后台任务与事务写入']) {
      expect(helpSearch(query).some(hit => hit.article.id === 'performance')).toBe(true)
    }
    expect(helpSearch('性能指标').map(hit => hit.section.id)).toEqual(expect.arrayContaining(['data', 'sustained-summary']))
    expect(helpSearch('MySQL 文件等待采集对照')[0]?.section.id).toBe('file-waits')
    expect(helpSearch('万行热点短测')[0]?.section.id).toBe('data-skewed')
    expect(helpSearch('万行热点长测')[0]?.section.id).toBe('data-steady')
    expect(helpSearch('万行热点复测')[0]?.section.id).toBe('data-skewed-repeat')
    expect(helpSearch('不同 Worker 数')[0]?.section.id).toBe('worker-counts')
  })
})
