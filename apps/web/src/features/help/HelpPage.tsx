import { useEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from 'react'
import { BookOpen, ChevronRight, ExternalLink, LoaderCircle, Search, Sparkles, ZoomIn } from 'lucide-react'
import type { ApiClient } from '../../lib/api'
import type { HelpAnswer, HelpStatus } from '../../lib/help'
import { Dialog } from '../../components/Dialog'
import { checkedAnswer, helpCatalog, helpLink, helpRoute, helpSearch } from './catalog'
import './help.css'

function inline(text: string, articleId: string): ReactNode[] {
  const nodes: ReactNode[] = []
  const pattern = /\[([^\]]+)\]\(([^)]+)\)|`([^`]+)`/g
  let start = 0
  for (const match of text.matchAll(pattern)) {
    nodes.push(text.slice(start, match.index))
    if (match[3]) nodes.push(<code key={match.index}>{match[3]}</code>)
    else {
      const [article, section] = match[2].split('#')
      const external = /^https:\/\//.test(match[2])
      nodes.push(<a key={match.index} href={external ? match[2] : helpLink(article.replace(/\.md$/, '') || articleId, section)} {...external ? { target: '_blank', rel: 'noopener noreferrer' } : {}}>{match[1]}</a>)
    }
    start = (match.index ?? 0) + match[0].length
  }
  nodes.push(text.slice(start))
  return nodes
}

function Body({ text, articleId, headingId, zoom }: { text: string; articleId: string; headingId: string; zoom: (value: { alt: string; src: string }) => void }) {
  const blocks = text.split(/\n\s*\n/)
  return <>{blocks.map((block, index) => {
    const code = block.match(/^```([a-zA-Z0-9_-]*)\n([\s\S]*?)\n```$/)
    if (code) return <pre key={index} aria-label={`代码示例${code[1] ? ` ${code[1]}` : ''}`}><code>{code[2]}</code></pre>
    const image = block.match(/^!\[([^\]]+)\]\((images\/[a-zA-Z0-9_.-]+)\)$/)
    if (image) return <figure key={index}><button type="button" className="help-image" onClick={() => zoom({ alt: image[1], src: `/help/${image[2]}` })} aria-label={`放大：${image[1]}`}><img src={`/help/${image[2]}`} alt={image[1]} loading="lazy" /><span><ZoomIn size={14} />放大查看</span></button><figcaption>{image[1]}</figcaption></figure>
    const lines = block.split('\n')
    if (lines.length >= 3 && lines.every(line => line.startsWith('|') && line.endsWith('|'))) {
      const [labels, dividers, ...rows] = lines.map(line => line.slice(1, -1).split('|').map(cell => cell.trim()))
      if (labels.length > 1 && dividers.length === labels.length && dividers.every(cell => /^:?-{3,}:?$/.test(cell))
          && rows.every(row => row.length === labels.length)) {
        const alignment = dividers.map<'left' | 'center' | 'right'>(cell => cell.endsWith(':') ? cell.startsWith(':') ? 'center' : 'right' : 'left')
        return <div key={index} className="table-wrap help-table" role="region" tabIndex={0} aria-labelledby={headingId}>
          <table aria-labelledby={headingId}>
            <thead><tr>{labels.map((label, i) => <th key={i} scope="col" style={{ textAlign: alignment[i] }}>{inline(label, articleId)}</th>)}</tr></thead>
            <tbody>{rows.map(([label, ...cells], row) => <tr key={row}>
              <th scope="row" style={{ textAlign: alignment[0] }}>{inline(label, articleId)}</th>
              {cells.map((cell, i) => <td key={i} style={{ textAlign: alignment[i + 1] }}>{inline(cell, articleId)}</td>)}
            </tr>)}</tbody>
          </table>
        </div>
      }
    }
    if (lines.every(line => /^\d+\. /.test(line))) return <ol key={index}>{lines.map((line, i) => <li key={i}>{inline(line.replace(/^\d+\. /, ''), articleId)}</li>)}</ol>
    if (lines.every(line => /^- /.test(line))) return <ul key={index}>{lines.map((line, i) => <li key={i}>{inline(line.slice(2), articleId)}</li>)}</ul>
    return <p key={index}>{inline(block.replaceAll('\n', ' '), articleId)}</p>
  })}</>
}

export function HelpPage({ api, route }: { api: ApiClient; route: string }) {
  const { article, sectionId } = helpRoute(route)
  const [query, setQuery] = useState('')
  const results = useMemo(() => helpSearch(query), [query])
  const [question, setQuestion] = useState('')
  const [status, setStatus] = useState<HelpStatus>()
  const [answer, setAnswer] = useState<HelpAnswer>()
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [zoomed, setZoomed] = useState<{ alt: string; src: string }>()
  const [topicsOpen, setTopicsOpen] = useState(() => window.matchMedia?.('(min-width: 701px)').matches ?? true)
  const [jump, setJump] = useState(0)
  const operation = useRef<AbortController | undefined>(undefined)
  const statusOperation = useRef<AbortController | undefined>(undefined)
  const generation = useRef(0)
  const groups = [...new Set(helpCatalog.articles.map(item => item.category))]
  useEffect(() => {
    const media = window.matchMedia?.('(min-width: 701px)')
    if (!media) return
    const update = () => setTopicsOpen(media.matches)
    media.addEventListener('change', update)
    return () => media.removeEventListener('change', update)
  }, [])
  useEffect(() => {
    const sequence = ++generation.current
    operation.current?.abort(); setAnswer(undefined); setQuestion(''); setError(''); setStatus(undefined); setBusy(false)
    const controller = new AbortController(); statusOperation.current = controller
    void api.helpStatus(controller.signal).then(value => {
      if (controller.signal.aborted || sequence !== generation.current) return
      if (value.revision !== helpCatalog.revision || typeof value.aiAvailable !== 'boolean') throw new Error('帮助资料已更新，请刷新页面后重新提问。')
      setStatus(value)
    }).catch(cause => { if (!controller.signal.aborted && sequence === generation.current) setError(cause instanceof Error ? cause.message : 'AI状态暂不可读，仍可使用普通搜索。') })
    return () => { ++generation.current; controller.abort(); operation.current?.abort() }
  }, [api])
  useEffect(() => {
    setQuery(''); setZoomed(undefined)
  }, [article?.id, sectionId, jump])
  useEffect(() => {
    if (query) return
    const id = sectionId || article?.sections[0]?.id
    const frame = requestAnimationFrame(() => {
      const element = id ? document.getElementById(`help-section-${id}`) : null
      if (element && sectionId) { element.scrollIntoView?.({ block: 'start' }); element.focus({ preventScroll: true }) }
    })
    return () => cancelAnimationFrame(frame)
  }, [article?.id, sectionId, jump, query])
  async function ask(event: FormEvent) {
    event.preventDefault()
    if (operation.current || !question.trim() || !status?.aiAvailable || status.revision !== helpCatalog.revision) return
    const sequence = generation.current
    const controller = new AbortController(); operation.current = controller
    setBusy(true); setAnswer(undefined); setError('')
    try {
      const value = checkedAnswer(await api.askHelp(question.trim(), helpCatalog.revision, controller.signal))
      if (!controller.signal.aborted && sequence === generation.current) setAnswer(value)
    } catch (cause) {
      if (!controller.signal.aborted && sequence === generation.current) setError(cause instanceof Error ? cause.message : '帮助AI暂不可用，请使用普通搜索。')
    } finally { if (operation.current === controller) { operation.current = undefined; setBusy(false) } }
  }
  return <div className="help-center" onClickCapture={event => {
    const link = (event.target as Element).closest('a')
    const href = link?.getAttribute('href')
    if (href?.startsWith('#help/') && href === window.location.hash) { event.preventDefault(); setJump(value => value + 1) }
  }}>
    <header className="help-heading"><div><p className="help-kicker"><BookOpen size={17} />使用指南</p><h1>帮助中心</h1><p className="muted">从第一份模型到可靠的业务操作，按任务查找步骤与说明。</p></div><form className="help-search" onSubmit={event => event.preventDefault()} role="search"><label htmlFor="help-search">搜索帮助文档</label><div><Search size={17} /><input id="help-search" className="field" type="search" placeholder="例如：恢复记录、继承、权限" value={query} onChange={event => setQuery(event.target.value)} maxLength={300} /></div></form></header>
    <div className="help-layout">
      <nav className="help-navigation" aria-label="帮助主题"><details open={topicsOpen} onToggle={event => setTopicsOpen(event.currentTarget.open)}><summary>全部主题</summary>{groups.map(group => <div key={group}><h2>{group}</h2>{helpCatalog.articles.filter(item => item.category === group).map(item => <a key={item.id} href={helpLink(item.id)} aria-current={article?.id === item.id ? 'page' : undefined}>{item.title}</a>)}</div>)}</details></nav>
      <article className="help-article" aria-label={query.trim() ? '帮助搜索结果' : article?.title ?? '未找到帮助主题'}>
        {query.trim() ? <><h2>搜索结果</h2><p className="muted" role="status">{results.length ? `找到 ${results.length} 个相关小节` : '没有匹配的小节，请缩短关键词或从主题目录查找。'}</p><div className="help-results">{results.map(({ article, section }) => <a key={`${article.id}-${section.id}`} href={helpLink(article.id, section.id)}><small>{article.title}</small><h3>{section.title}<ChevronRight size={15} /></h3><p>{section.text.slice(0, 150)}…</p></a>)}</div></>
          : article ? <><p className="muted help-path">{article.category}<ChevronRight size={13} />{article.title}</p><h2 className="help-title">{article.title}</h2><p className="help-summary">{article.summary}</p>{sectionId && !article.sections.some(section => section.id === sectionId) && <p className="notice" role="status">该小节已不存在，已打开当前完整主题。</p>}{article.sections.map(section => <section className="help-section" key={section.id}><h3 id={`help-section-${section.id}`} tabIndex={-1}><a href={helpLink(article.id, section.id)}>{section.title}</a></h3><Body text={section.body} articleId={article.id} headingId={`help-section-${section.id}`} zoom={setZoomed} /></section>)}<footer className="help-related"><h3>相关主题</h3>{article.related.map(id => { const related = helpCatalog.articles.find(item => item.id === id)!; return <a key={id} href={helpLink(id)}>{related.title}<ChevronRight size={14} /></a> })}<small className="muted">帮助资料随当前应用发布更新 · 示例图片不包含真实业务资料</small></footer></>
          : <><h2>未找到帮助主题</h2><p>请从左侧目录重新选择，或搜索要完成的任务。</p><a href={helpLink('getting-started')}>阅读入门指南</a></>}
      </article>
      <aside className="help-aside" aria-label="本篇目录与AI询问">
        {article && !query.trim() && <nav aria-label="本篇目录"><h2>本篇内容</h2>{article.sections.map(section => <a key={section.id} href={helpLink(article.id, section.id)}>{section.title}</a>)}</nav>}
        <section className="help-ai"><h2><Sparkles size={18} />询问帮助AI</h2><p className="muted">仅发送你输入的问题和帮助资料，不自动读取业务记录。回答引用当前帮助原文。</p>
          {!status?.aiAvailable && <p className="notice" role="status">{status ? '帮助AI尚未配置，普通搜索可直接使用。' : error ? 'AI状态暂不可读，普通搜索仍可使用。' : '正在核对AI状态；你可以先阅读或搜索帮助。'}</p>}
          <form onSubmit={event => void ask(event)}><label htmlFor="help-question">你想完成什么操作？</label><textarea id="help-question" className="field" rows={4} maxLength={600} value={question} onChange={event => setQuestion(event.target.value)} placeholder="例如：怎样恢复误删的记录？" /><button type="submit" className="button primary" disabled={busy || !question.trim() || !status?.aiAvailable}>{busy ? <LoaderCircle size={15} className="spin" /> : <Sparkles size={15} />}{busy ? '正在查找依据…' : '询问帮助AI'}</button>{busy && <button type="button" className="button" onClick={() => { operation.current?.abort(); operation.current = undefined; setBusy(false) }}>取消询问</button>}</form>
          {error && <p className="notice notice-error" role="alert">{error}</p>}
          {answer && <div className="help-answer" aria-live="polite"><h3>{answer.status === 'answered' ? '可参考以下帮助原文' : '当前帮助资料不足以回答这个问题'}</h3>{answer.passages.map((passage, index) => { const source = answer.sources.find(item => item.id === passage.sourceId)!; return <blockquote key={index}><p>{passage.quote}</p><a href={helpLink(source.articleId, source.sectionId)}><ExternalLink size={13} />{source.title}</a></blockquote> })}{answer.status === 'insufficient' && <p>试试更具体的操作名称，或打开相关主题核对。</p>}{answer.suggestions.length > 0 && <details><summary>相关帮助原文</summary>{answer.suggestions.map(source => <a key={source.id} href={helpLink(source.articleId, source.sectionId)}>{source.title}</a>)}</details>}</div>}
        </section>
      </aside>
    </div>
    {zoomed && <Dialog title="查看帮助配图" wide onClose={() => setZoomed(undefined)}><figure className="help-zoom"><img src={zoomed.src} alt={zoomed.alt} /><figcaption>{zoomed.alt}</figcaption></figure></Dialog>}
  </div>
}
