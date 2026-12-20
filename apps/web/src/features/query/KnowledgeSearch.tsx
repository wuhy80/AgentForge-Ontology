import { useEffect, useRef, useState } from 'react'
import { LoaderCircle, RefreshCw, Search, Sparkles } from 'lucide-react'
import type { ApiClient } from '../../lib/api'
import type { DefinitionRecord, QueryContextModel } from '../../lib/types'
import type { KnowledgeAnswer, SemanticHit, SemanticResult } from '../../lib/semantic'
import { InstanceDialog } from './InstanceDialog'
import { errorMessage } from './query'

function semanticModels(models: QueryContextModel[]) {
  return models.filter(model => model.fields.some(field => field.searchable === true && field.semanticSearchable === true))
}

function validHits(hits: SemanticHit[], selected: string[]) {
  if (!Array.isArray(hits) || hits.length > 25 || hits.some(hit => !hit.id || !selected.includes(hit.schemaId) || !hit.recordId || !hit.recordEtag || !hit.fieldId || typeof hit.text !== 'string' || !Number.isFinite(hit.score))) throw new Error('检索来源响应无效，请重新运行。')
}

export function KnowledgeSearch({ api, categoryId, onKeyword }: { api: ApiClient; categoryId: string; onKeyword: () => void }) {
  const [models, setModels] = useState<QueryContextModel[]>([])
  const [cursor, setCursor] = useState<string>()
  const [selected, setSelected] = useState<string[]>([])
  const [mode, setMode] = useState<'semantic' | 'hybrid'>('hybrid')
  const [text, setText] = useState('')
  const [available, setAvailable] = useState(false)
  const [answerAvailable, setAnswerAvailable] = useState(false)
  const [result, setResult] = useState<SemanticResult>()
  const [answer, setAnswer] = useState<KnowledgeAnswer>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [opened, setOpened] = useState<{ record: DefinitionRecord; id: string }>()
  const request = useRef<AbortController | undefined>(undefined)
  const generation = useRef(0)
  function clear(close = true) { request.current?.abort(); request.current = undefined; setBusy(false); setResult(undefined); setAnswer(undefined); if (close) setOpened(undefined) }
  useEffect(() => {
    const sequence = ++generation.current, controller = new AbortController()
    clear(); setModels([]); setCursor(undefined); setSelected([]); setText(''); setAvailable(false); setAnswerAvailable(false); setError(''); setBusy(true)
    Promise.all([api.dataCapabilities(controller.signal), api.queryContext({ categoryId, limit: 50 }, controller.signal)]).then(([capabilities, page]) => {
      if (controller.signal.aborted || sequence !== generation.current) return
      setAvailable(capabilities.semanticSearch === true)
      setAnswerAvailable(capabilities.knowledgeAnswers === true)
      const eligible = semanticModels(page.models)
      setModels(eligible); setCursor(page.nextCursor)
      if (!page.nextCursor && eligible.length <= 8) setSelected(eligible.map(model => model.schemaId))
    }).catch(cause => { if (!controller.signal.aborted && sequence === generation.current) setError(errorMessage(cause)) })
      .finally(() => { if (!controller.signal.aborted && sequence === generation.current) setBusy(false) })
    return () => { ++generation.current; controller.abort(); request.current?.abort() }
  }, [api, categoryId])
  async function more() {
    clear(); setError(''); const controller = new AbortController(); request.current = controller; setBusy(true)
    try {
      const page = await api.queryContext({ categoryId, cursor, limit: 50 }, controller.signal)
      if (controller.signal.aborted) return
      const eligible = semanticModels(page.models)
      setModels(previous => [...previous, ...eligible])
      setCursor(page.nextCursor)
    }
    catch (cause) { if (!controller.signal.aborted) setError(errorMessage(cause)) }
    finally { if (request.current === controller) { request.current = undefined; setBusy(false) } }
  }
  async function run(kind: 'search' | 'ask') {
    if (busy || !selected.length || !text.trim() || !available || kind === 'ask' && !answerAvailable) return
    clear(); setError(''); const sequence = generation.current, controller = new AbortController(); request.current = controller; setBusy(true)
    const input = { text: text.trim(), schemaIds: [...selected], categoryId, mode, limit: 20 }
    try {
      if (kind === 'search') {
        const value = await api.semanticSearch(input, controller.signal)
        validHits(value.data, input.schemaIds)
        if (value.mode !== mode || typeof value.hasMore !== 'boolean') throw new Error('检索模式或范围响应不匹配，请重新运行。')
        if (!controller.signal.aborted && sequence === generation.current) setResult(value)
      } else {
        const value = await api.askKnowledge(input, controller.signal)
        validHits(value.citations, input.schemaIds)
        if (typeof value.answer !== 'string' || typeof value.insufficient !== 'boolean' || (!value.insufficient && !value.citations.length) || value.insufficient && value.citations.length) throw new Error('回答缺少有效引用，请重新检索原文。')
        if (!controller.signal.aborted && sequence === generation.current) setAnswer(value)
      }
    } catch (cause) { if (!controller.signal.aborted && sequence === generation.current) { setResult(undefined); setAnswer(undefined); setError(errorMessage(cause)) } }
    finally { if (request.current === controller) { request.current = undefined; setBusy(false) } }
  }
  async function open(hit: SemanticHit) {
    request.current?.abort(); const controller = new AbortController(); request.current = controller
    try {
      const context = await api.queryContext({ schemaId: hit.schemaId, limit: 1 }, controller.signal)
      const model = context.models.find(model => model.schemaId === hit.schemaId)
      if (!model) throw new Error('当前来源模型不可读取，请重新检索并核对权限。')
      // Business discovery must not require definition-author privileges.
      const record: DefinitionRecord = { status: 'active', etag: '', definition: { id: model.schemaId, tenantId: '', categoryId: model.categoryId, groupId: '', kind: 'schema', name: model.name, schema: { mode: 'schema_2_db', storageLayout: 'single', properties: model.fields } } }
      if (!controller.signal.aborted) setOpened({ record, id: hit.recordId })
    }
    catch (cause) { if (!controller.signal.aborted) { clear(); setError(errorMessage(cause)) } }
    finally { if (request.current === controller) request.current = undefined }
  }
  function evidence(hit: SemanticHit, index: number) { return <article className="search-hit" key={hit.id}><h3>{index + 1}. {hit.schemaName} · {hit.fieldName}</h3><p style={{ whiteSpace: 'pre-wrap' }}>{hit.text}</p><button type="button" className="button subtle" onClick={() => void open(hit)}>打开当前来源记录</button><small className="muted">打开时重新检查当前权限与内容</small></article> }
  return <section className="card fulltext-search" aria-label="语义检索与知识问答"><h2>语义检索与知识问答</h2><p className="muted">按当前授权内容搜索语义或组合关键词排序。提问会把问题与检索到的业务片段发送给配置的模型服务；回答附当前来源，不执行业务操作。</p>
    {!busy && !available && <p className="notice" role="status">语义模型尚未配置，仍可切回关键词检索。</p>}
    {error && <p className="notice notice-error" role="alert">{error}</p>}
    <fieldset className="query-related-fields" disabled={busy}>
      <legend>检索模型（最多8个）</legend>
      {models.map(model => <label key={model.schemaId}><input type="checkbox" checked={selected.includes(model.schemaId)}
        disabled={!selected.includes(model.schemaId) && selected.length >= 8}
        onChange={event => { clear(); setSelected(previous => event.target.checked ? [...previous, model.schemaId] : previous.filter(id => id !== model.schemaId)) }} />{model.name}</label>)}
      {!busy && !error && !models.length && <p className="muted" role="status">{cursor
        ? '尚未找到支持语义检索的模型，请加载更多模型。'
        : '当前目录没有支持语义检索的模型。要搜索外部映射模型的全文字段，请切回关键词检索。'}</p>}
    </fieldset>
    {cursor && <button type="button" className="button" disabled={busy} onClick={() => void more()}><RefreshCw size={14} />加载更多模型</button>}
    <form onSubmit={event => { event.preventDefault(); void run('search') }}><div className="query-related-add"><label className="field">检索模式<select value={mode} onChange={event => { clear(); setMode(event.target.value as 'semantic' | 'hybrid') }}><option value="hybrid">混合检索</option><option value="semantic">语义检索</option></select></label><label className="field">问题或检索内容<input value={text} maxLength={512} onChange={event => { clear(); setText(event.target.value) }} placeholder="例如：怎样维护我的轿车？" /></label></div><div className="model-inline-actions"><button className="button primary" disabled={busy || !available || !selected.length || [...text.trim()].length < 2}><Search size={15} />检索原文</button><button type="button" className="button" disabled={busy || !available || !answerAvailable || !selected.length || [...text.trim()].length < 2} onClick={() => void run('ask')}><Sparkles size={15} />根据资料回答</button><button type="button" className="button subtle" onClick={onKeyword}>切回关键词检索</button>{busy && <button type="button" className="button" onClick={() => clear()}>取消请求</button>}</div></form>
    {busy && <p className="muted" role="status"><LoaderCircle className="spin" size={15} />正在读取当前授权资料并检索…</p>}
    {result && <section aria-label="语义检索结果"><p className="muted">返回 {result.data.length} 个当前片段，模式：{result.mode === 'hybrid' ? '混合检索' : '语义检索'}</p>{!result.data.length && <p>没有找到当前可读的内容。</p>}{result.data.map(evidence)}{result.hasMore && <p className="muted">仍有其他片段，可缩小模型范围或细化问题；当前结果不提供分页游标。</p>}</section>}
    {answer && <section aria-label="知识问答结果" aria-live="polite"><h3>{answer.insufficient ? '资料依据不足' : '根据当前资料回答'}</h3><p style={{ whiteSpace: 'pre-wrap' }}>{answer.answer}</p>{answer.citations.map(evidence)}</section>}
    {opened && <InstanceDialog api={api} schema={opened.record} instanceId={opened.id} onClose={() => setOpened(undefined)} onChanged={() => clear(false)} onForbidden={message => { clear(); setError(message) }} />}
  </section>
}
