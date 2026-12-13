import { useEffect, useRef, useState } from 'react'
import { CheckCheck, LoaderCircle, RefreshCw, X } from 'lucide-react'
import { ApiError, type ApiClient } from '../../lib/api'
import type { DataQualityCatalog, DataQualityCheckResult, DefinitionRecord } from '../../lib/types'
import { errorMessage, propertyValueText } from '../query/query'
import { InstanceDialog } from '../query/InstanceDialog'

export function DataQualityPanel({ api, schemaId, active, hasCurrent, draft }: {
  api: ApiClient; schemaId: string; active: boolean; hasCurrent: boolean; draft: boolean
}) {
  const [catalog, setCatalog] = useState<DataQualityCatalog>()
  const [available, setAvailable] = useState<boolean>()
  const [rules, setRules] = useState<string[]>([])
  const [result, setResult] = useState<DataQualityCheckResult>()
  const [page, setPage] = useState(0)
  const [cursors, setCursors] = useState<(string | undefined)[]>([undefined])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const [reload, setReload] = useState(0)
  const [opened, setOpened] = useState<{ model: DefinitionRecord; id: string }>()
  const request = useRef<AbortController | undefined>(undefined)
  useEffect(() => {
    request.current?.abort(); setCatalog(undefined); setResult(undefined); setOpened(undefined); setError(''); setNotice(''); setBusy(false)
    if (!active || !hasCurrent) return
    const controller = new AbortController(); request.current = controller; setBusy(true)
    void (async () => {
      try {
        const caps = await api.dataCapabilities(controller.signal)
        if (controller.signal.aborted) return
        setAvailable(caps.dataQuality === true)
        if (!caps.dataQuality) return
        const next = await api.getDataQuality(schemaId, controller.signal)
        if (!controller.signal.aborted) { setCatalog(next); setRules(next.rules.map(rule => rule.id)) }
      } catch (cause) { if (!controller.signal.aborted) setError(errorMessage(cause)) }
      finally { if (!controller.signal.aborted) setBusy(false) }
    })()
    return () => controller.abort()
  }, [api, schemaId, active, hasCurrent, reload])
  useEffect(() => () => request.current?.abort(), [])

  function invalidate() { request.current?.abort(); setBusy(false); setResult(undefined); setPage(0); setCursors([undefined]); setNotice('') }
  async function check(index = 0, nextCursors: (string | undefined)[] = [undefined]) {
    if (!rules.length) return
    request.current?.abort(); const controller = new AbortController(); request.current = controller
    setBusy(true); setError(''); setNotice(''); setResult(undefined)
    try {
      const next = await api.checkDataQuality(schemaId, { ruleIds: rules, limit: 50, ...(nextCursors[index] ? { cursor: nextCursors[index] } : {}) }, controller.signal)
      if (!controller.signal.aborted) { setResult(next); setPage(index); setCursors(nextCursors) }
    } catch (cause) {
      if (!controller.signal.aborted) {
        setError(errorMessage(cause)); setResult(undefined)
        if (cause instanceof ApiError && [401, 403].includes(cause.status)) { setCatalog(undefined); setOpened(undefined) }
      }
    } finally { if (!controller.signal.aborted) setBusy(false) }
  }
  async function open(id: string) {
    request.current?.abort(); const controller = new AbortController(); request.current = controller; setBusy(true); setError('')
    try {
      const model = await api.getCurrent(schemaId, controller.signal)
      if (!controller.signal.aborted) setOpened({ model, id })
    } catch (cause) { if (!controller.signal.aborted) setError(errorMessage(cause)) }
    finally { if (!controller.signal.aborted) setBusy(false) }
  }
  if (!active) return null
  return <section className="model-quality-check" aria-label="数据质量检查">
    <div className="model-section-heading"><div><h3><CheckCheck size={17} />检查已有记录</h3><p className="muted">按当前权限逐批检查，重复比较覆盖全部可见记录。修正异常后可重新核对。</p></div></div>
    {!hasCurrent ? <p className="model-inline-empty">请先发布模型和质量规则，再检查已有记录。</p> : <>
      {draft && <p className="notice">这里使用已发布的规则和数据，草稿修改将在发布后参与检查。</p>}
      {available === false && <p className="model-inline-empty">当前 Data 服务尚未提供数据质量检查。</p>}
      {error && <div className="notice notice-error" role="alert">{error}</div>}
      {notice && <p className="notice" role="status">{notice}</p>}
      {busy && <p className="muted" role="status"><LoaderCircle size={15} className="model-spin" />正在核对数据…</p>}
      {catalog && <>
        {!catalog.rules.length ? <p className="model-inline-empty">当前没有可用的已发布质量规则。规则涉及的全部字段均需可读。</p>
          : <fieldset className="model-quality-field-options" disabled={busy}><legend>选择检查规则</legend>{catalog.rules.map(rule => <label className="model-checkbox" key={rule.id}><input type="checkbox" checked={rules.includes(rule.id)} onChange={event => { invalidate(); setRules(previous => event.target.checked ? [...previous, rule.id] : previous.filter(id => id !== rule.id)) }} />{rule.name}</label>)}</fieldset>}
        <div className="model-data-preview-toolbar">
          <button className="button primary" type="button" disabled={busy || !rules.length} onClick={() => void check()}><RefreshCw size={15} />{result ? '重新检查' : '开始检查'}</button>
          <button className="button subtle" type="button" disabled={busy} onClick={() => setReload(value => value + 1)}>刷新规则</button>
          {busy && <button className="button subtle" type="button" onClick={() => { request.current?.abort(); setBusy(false); setNotice('本次检查已取消，可重新开始。') }}><X size={14} />取消检查</button>}
        </div>
      </>}
      {!catalog && !busy && error && <button className="button" type="button" onClick={() => setReload(value => value + 1)}>重新读取规则</button>}
      {result && <>
        <p role="status">第 {page + 1} 批检查 {result.checked} 条记录，发现 {result.data.length} 条异常。</p>
        {!result.data.length && <p className="model-inline-empty">本批未发现所选规则的异常。{result.hasMore ? '仍有记录尚未检查，请继续。' : '已检查到末尾；数据变化后可重新开始核对。'}</p>}
        {!!result.data.length && <div className="table-wrap"><table aria-label="数据质量异常"><thead><tr><th>记录</th><th>异常规则</th>{result.fields.map(field => <th key={field.id}>{field.name}</th>)}<th>操作</th></tr></thead><tbody>{result.data.map(issue => <tr key={issue.instance.id}>
          <td><code>{issue.instance.id}</code></td><td>{issue.ruleIds.map(id => result.rules.find(rule => rule.id === id)?.name ?? id).join('、')}</td>
          {result.fields.map(field => <td key={field.id}><span className="model-data-preview-cell">{propertyValueText(field, issue.instance.values[field.id])}</span></td>)}
          <td><button className="button subtle" type="button" disabled={busy} onClick={() => void open(issue.instance.id)}>查看并修正</button></td>
        </tr>)}</tbody></table></div>}
        <div className="model-data-preview-toolbar"><button className="button" type="button" disabled={busy || !page} onClick={() => void check(page - 1, cursors.slice(0, page))}>上一批</button>
          <button className="button" type="button" disabled={busy || !result.hasMore || !result.nextCursor} onClick={() => void check(page + 1, [...cursors, result.nextCursor])}>继续检查</button></div>
      </>}
    </>}
    {opened && <InstanceDialog api={api} schema={opened.model} instanceId={opened.id} onClose={() => setOpened(undefined)} onChanged={() => { setNotice('记录已保存，正在重新检查。'); void check() }} onForbidden={message => { setOpened(undefined); setResult(undefined); setError(message) }} />}
  </section>
}
