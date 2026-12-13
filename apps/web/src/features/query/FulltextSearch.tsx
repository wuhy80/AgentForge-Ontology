import { useEffect, useRef, useState } from 'react'
import { Search, RefreshCw } from 'lucide-react'
import { ApiClient } from '../../lib/api'
import type { FulltextSearchResult, QueryContextModel } from '../../lib/types'
import { errorMessage } from './query'
import { InstanceDialog } from './InstanceDialog'

export function FulltextSearch({ api, categoryId }: { api: ApiClient; categoryId: string }) {
  const [models, setModels] = useState<QueryContextModel[]>([])
  const [modelCursor, setModelCursor] = useState<string>()
  const [selected, setSelected] = useState<string[]>([])
  const [text, setText] = useState('')
  const [result, setResult] = useState<FulltextSearchResult>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const request = useRef<AbortController | undefined>(undefined)
  const [opened, setOpened] = useState<{ record: import('../../lib/types').DefinitionRecord; id: string }>()
  useEffect(() => {
    const controller = new AbortController()
    setBusy(true)
    api.queryContext({ categoryId, limit: 50 }, controller.signal).then(page => {
      if (controller.signal.aborted) return
      const eligible = page.models.filter(model => model.fields.some(field => field.searchable))
      setModels(eligible); setModelCursor(page.nextCursor)
      if (!page.nextCursor && eligible.length <= 8) setSelected(eligible.map(model => model.schemaId))
    }).catch(cause => { if (!controller.signal.aborted) setError(errorMessage(cause)) })
      .finally(() => { if (!controller.signal.aborted) setBusy(false) })
    return () => { controller.abort(); request.current?.abort() }
  }, [api, categoryId])
  function invalidate(closeOpened = true) { request.current?.abort(); setBusy(false); setResult(undefined); if (closeOpened) setOpened(undefined) }
  async function moreModels() {
    request.current?.abort()
    const controller = new AbortController(); request.current = controller
    setBusy(true); setError('')
    try {
      const page = await api.queryContext({ categoryId, cursor: modelCursor, limit: 50 }, controller.signal)
      if (!controller.signal.aborted) {
        setModels(previous => [...previous, ...page.models.filter(model => model.fields.some(field => field.searchable))])
        setModelCursor(page.nextCursor)
      }
    } catch (cause) { if (!controller.signal.aborted) setError(errorMessage(cause)) }
    finally { if (!controller.signal.aborted) setBusy(false) }
  }
  async function search(cursor?: string) {
    request.current?.abort()
    const controller = new AbortController(); request.current = controller
    setBusy(true); setError(''); setOpened(undefined)
    if (!cursor) setResult(undefined)
    try {
      const page = await api.search({ text, schemaIds: selected, categoryId, limit: 20, ...(cursor ? { cursor } : {}) }, controller.signal)
      if (!controller.signal.aborted) setResult(page)
    } catch (cause) { if (!controller.signal.aborted) { setResult(undefined); setError(errorMessage(cause)) } }
    finally { if (!controller.signal.aborted) setBusy(false) }
  }
  async function open(schemaId: string, id: string) {
    request.current?.abort()
    const controller = new AbortController(); request.current = controller
    try {
      const record = await api.getCurrent(schemaId, controller.signal)
      if (!controller.signal.aborted) setOpened({ record, id })
    } catch (cause) { if (!controller.signal.aborted) setError(errorMessage(cause)) }
  }
  return <section className="card fulltext-search" aria-label="全文检索">
    <h2>全文检索</h2>
    <p className="muted">搜索已发布全文索引的内容。每个关键词至少两个字，可用空格分隔；仅搜索当前有权读取的字段和记录。</p>
    {error && <div className="notice notice-error" role="alert">{error}</div>}
    <fieldset disabled={busy} className="query-related-fields"><legend>检索模型（最多8个）</legend>
      {models.map(model => <label key={model.schemaId}><input type="checkbox" checked={selected.includes(model.schemaId)}
        disabled={!selected.includes(model.schemaId) && selected.length >= 8} onChange={event => { invalidate(); setSelected(ids => event.target.checked ? [...ids, model.schemaId] : ids.filter(id => id !== model.schemaId)) }} />{model.name}</label>)}
      {!models.length && <p className="muted">当前目录没有可搜索的全文索引。请先在模型的索引信息中配置并发布全文索引。</p>}
    </fieldset>
    {modelCursor && <button type="button" className="button" disabled={busy} onClick={() => void moreModels()}><RefreshCw size={14} />加载更多模型</button>}
    <form className="query-related-add" onSubmit={event => { event.preventDefault(); void search() }}>
      <label className="field">关键词<input value={text} onChange={event => { invalidate(); setText(event.target.value) }} placeholder="例如 知识图谱" /></label>
      <button className="button primary" disabled={busy || !selected.length || !text.trim()}><Search size={16} />{busy ? '正在检索…' : '搜索'}</button>
    </form>
    {result && <section aria-label="检索结果">
      <p className="muted">本页 {result.data.length} 条，按模型与对象标识稳定排序</p>
      {!result.data.length && <p>没有找到匹配内容。</p>}
      {result.data.map(hit => <article className="search-hit" key={hit.schemaId + hit.id}>
        <button type="button" className="button subtle" onClick={() => void open(hit.schemaId, hit.id)}>{hit.schemaName} · 打开记录</button>
        {hit.fields.map(field => <div key={field.fieldId}><strong>{field.name}</strong><p>{field.fragments.map((fragment, i) => fragment.match ? <mark key={i}>{fragment.text}</mark> : <span key={i}>{fragment.text}</span>)}</p></div>)}
      </article>)}
      {result.hasMore && <button type="button" className="button" disabled={busy || !result.nextCursor} onClick={() => void search(result.nextCursor)}>下一页</button>}
    </section>}
    {opened && <InstanceDialog api={api} schema={opened.record} instanceId={opened.id} onClose={() => setOpened(undefined)} onChanged={() => invalidate(false)} onForbidden={message => { invalidate(); setError(message) }} />}
  </section>
}
