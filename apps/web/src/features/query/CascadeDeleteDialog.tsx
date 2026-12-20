import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { AlertTriangle, RefreshCw, Trash2 } from 'lucide-react'
import { Dialog } from '../../components/Dialog'
import { ApiError, type ApiClient } from '../../lib/api'
import type { CascadeDeletePreview, CascadeDeleteRequest, CascadeDeleteResult, Instance } from '../../lib/types'
import './cascade-delete.css'

type Root = Pick<Instance, 'schemaId' | 'id' | 'etag'>
type Receipt = Root & { batch: boolean; body: CascadeDeleteRequest; objectCount: number; linkCount: number }
const retained = 50
const resume = '如需继续，请重新打开根对象，预览实际剩余范围并再次确认。系统不会自动续删。'

// Only this signed-in client can recover an uncertain request. Do not retain
// business values, the preview tree, or credentials in browser storage.
function createReceipts() {
  let pending: Receipt[] = []
  const listeners = new Set<() => void>()
  return {
    read: () => pending,
    subscribe(listener: () => void) {
      listeners.add(listener)
      return () => { listeners.delete(listener) }
    },
    update(receipt: Receipt, add: boolean) {
      pending = add ? [...pending, receipt] : pending.filter(item => item !== receipt)
      listeners.forEach(listener => listener())
    },
  }
}
const sessions = new WeakMap<ApiClient, ReturnType<typeof createReceipts>>()
function receipts(api: ApiClient) {
  if (!sessions.has(api)) sessions.set(api, createReceipts())
  return sessions.get(api)!
}

export function useCascadeReceipts(api: ApiClient) {
  const store = receipts(api)
  return useSyncExternalStore(store.subscribe, store.read)
}

// Check the disclosed plan before presenting it for confirmation. The server
// alone authorizes the operation and verifies the plan again at execution.
export function validCascadePlan(plan: CascadeDeletePreview, root: Root, batch = false) {
  if (!plan || !Array.isArray(plan.objects) || plan.objects.length !== plan.objectCount ||
    plan.linkCount !== plan.objectCount - 1 || plan.linkCount < 1 ||
    typeof plan.confirmation !== 'string' || !plan.confirmation.trim() || typeof plan.expiresAt !== 'string' ||
    !/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)$/.test(plan.expiresAt) || !Number.isFinite(Date.parse(plan.expiresAt))) return false
  if (batch) {
    const count = plan.objectCount - retained
    if (count < 1 || count > 50 || plan.batchObjectCount !== count || plan.batchLinkCount !== count) return false
  } else if (plan.objectCount > retained || plan.batchObjectCount !== undefined || plan.batchLinkCount !== undefined) return false
  const positions = new Map<string, number>()
  const edges = new Set<string>()
  let depth = 0
  let lastParent = 0
  const id = (value: unknown) => typeof value === 'string' && !!value.trim()
  for (const [index, node] of plan.objects.entries()) {
    if (!node || !id(node.schemaId) || !id(node.id) || !Number.isInteger(node.depth) || node.depth < depth) return false
    const key = JSON.stringify([node.schemaId, node.id])
    if (positions.has(key)) return false
    if (index === 0) {
      if (node.schemaId !== root.schemaId || node.id !== root.id || node.depth !== 0 ||
        node.parentId || node.parentSchemaId || node.linkId || node.edgeId) return false
    } else {
      const edge = JSON.stringify([node.linkId, node.edgeId])
      const parent = positions.get(JSON.stringify([node.parentSchemaId, node.parentId]))
      if (![node.linkId, node.edgeId, node.parentSchemaId, node.parentId].every(id) || edges.has(edge) ||
        parent === undefined || plan.objects[parent].depth !== node.depth - 1 || (batch && parent < lastParent)) return false
      lastParent = parent
      edges.add(edge)
    }
    depth = node.depth
    positions.set(key, index)
  }
  return plan.maxDepth === depth
}

function failure(status: number, code?: string, batch = false) {
  if (code === 'cascade_changed') return '删除范围、模型定义或权限已变化，请重新预览并核对。'
  if (code === 'cascade_expired') return '确认已过期，请重新预览并核对删除范围。'
  if (code === 'cascade_storage') return '级联删除只支持平台托管的单表模型。'
  if (code === 'cascade_unavailable') return '级联删除服务暂不可用，请稍后再试。'
  if (status === 401 || status === 403) return '当前无权读取或删除全部对象及关系，请重新核对权限。'
  if (status === 404) return '根对象不存在或不可访问，请重新查询。'
  if (status === 412 || status === 428) return '根对象的并发凭证已失效，请关闭详情并重新读取。'
  if (status === 422 && batch) return '分批删除仅支持整棵树有 51 至 100 个对象，且关联检查未超限。请核对范围，关闭后重新打开根对象再预览。'
  if (status === 422 && code === 'cascade_budget') return '一次级联删除最多 50 个对象。本次范围或关联检查超限，未执行删除。整棵树有 51 至 100 个对象时，可预览分批删除。'
  if (status === 422) return '请检查删除范围。对象和关系合计最多 100 项。'
  if (status === 409) return '请核对根对象和删除范围。根对象须无上级且有部件，每级关系均须允许级联删除，不能有其他限制关系。计划发生变化时请重新预览。'
  return '未能确认删除范围，请检查访问权限和服务状态。'
}

function Plan({ plan, batch }: { plan: CascadeDeletePreview; batch: boolean }) {
  const firstDeletion = useRef<HTMLLIElement>(null)
  const positions = new Map(plan.objects.map((node, index) => [JSON.stringify([node.schemaId, node.id]), index + 1]))
  return <>
    {batch ? <>
      <div className="notice query-warning"><AlertTriangle size={16} />
        <span>整棵树共 {plan.objectCount} 个对象、{plan.linkCount} 条关系，最大深度 {plan.maxDepth}。按广度优先顺序，仅删除末尾部件及各自的入边。本批独立提交，后续操作失败也不会回滚本批。</span>
      </div>
      <div className="cascade-summary">
        <span>保留前 50 个对象（含根）及 49 条关系</span>
        <strong>本批删除 {plan.batchObjectCount} 个对象、{plan.batchLinkCount} 条关系</strong>
        <button type="button" className="button" onClick={() => {
          firstDeletion.current?.focus({ preventScroll: true })
          firstDeletion.current?.scrollIntoView({ block: 'start' })
        }}>定位本批首项</button>
      </div>
    </> : <div className="notice query-warning"><AlertTriangle size={16} />
      <span>将删除根对象及全部列出的部件，共 {plan.objectCount} 个对象、{plan.linkCount} 条关系，最大深度 {plan.maxDepth}。请逐项核对，不能一键撤销。</span>
    </div>}
    <ol className="cascade-plan" aria-label="级联删除范围" tabIndex={0}>
      {plan.objects.map((node, index) => <li key={index} className={batch && index >= retained ? 'cascade-removal' : undefined}
        ref={batch && index === retained ? firstDeletion : undefined} tabIndex={batch && index === retained ? -1 : undefined}>
        <strong>{batch && (index < retained ? '保留 · ' : '本批删除 · ')}#{index + 1} {index ? `部件 · 深度 ${node.depth} · 上级 #${positions.get(JSON.stringify([node.parentSchemaId, node.parentId]))}` : '根对象 · 深度 0'}</strong>
        <span>模型 <code>{node.schemaId}</code></span><span>实例 <code>{node.id}</code></span>
        {index > 0 && <><span>关系 <code>{node.linkId}</code></span><span>关系实例 <code>{node.edgeId}</code></span></>}
      </li>)}
    </ol>
    <p className="muted">确认有效期为 5 分钟，截止到本地时间 <time dateTime={plan.expiresAt}>{new Date(plan.expiresAt).toLocaleString('zh-CN', { hour12: false })}</time>。</p>
  </>
}

type Props = {
  api: ApiClient; root: Root; pending?: Receipt
  onClose: (committed: boolean) => void; onCommitted?: (message: string, batch: boolean) => void; onForbidden?: (message: string) => void
}

export function CascadeDeleteDialog({ api, root, pending, onClose, onCommitted, onForbidden }: Props) {
  const { schemaId, id, etag } = root
  const [receipt, setReceipt] = useState(pending)
  const [batch, setBatch] = useState(pending?.batch ?? false)
  const [offerBatch, setOfferBatch] = useState(false)
  const [plan, setPlan] = useState<CascadeDeletePreview>()
  const [accepted, setAccepted] = useState(false)
  const [busy, setBusy] = useState<'preview' | 'execute' | 'status' | ''>(pending ? '' : 'preview')
  const [message, setMessage] = useState('')
  const [done, setDone] = useState(false)
  const [refresh, setRefresh] = useState(0)
  const alive = useRef(false)
  const inFlight = useRef(false)
  useEffect(() => { alive.current = true; return () => { alive.current = false } }, [])

  useEffect(() => {
    if (pending) return
    const controller = new AbortController()
    const signal = controller.signal
    setBusy('preview'); setPlan(undefined); setAccepted(false); setMessage(''); setOfferBatch(false)
    // A discarded StrictMode mount must not consume a second preview.
    Promise.resolve().then(() => {
      if (!signal.aborted) return batch ? api.previewCascadeDeleteBatch(schemaId, id, etag, signal)
        : api.previewCascadeDelete(schemaId, id, etag, signal)
    }).then(value => {
      if (signal.aborted) return
      if (!value || !validCascadePlan(value, { schemaId, id, etag }, batch)) setMessage('预览范围不完整或与根对象不符，无法执行。')
      else setPlan(value)
    }).catch(cause => {
      if (signal.aborted) return
      const status = cause instanceof ApiError ? cause.status : 0
      const code = cause instanceof ApiError ? cause.code : undefined
      setOfferBatch(!batch && status === 422 && code === 'cascade_budget')
      setMessage(failure(status, code, batch))
      if (status === 401 || status === 403) onForbidden?.(failure(status))
    }).finally(() => { if (!signal.aborted) setBusy('') })
    return () => controller.abort()
    // Callback identity changes must never initiate a new request.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [api, schemaId, id, etag, pending, refresh, batch])

  function expire() {
    setPlan(undefined); setAccepted(false); setMessage('确认已过期，请重新预览并核对删除范围。')
  }
  useEffect(() => {
    if (!plan) return
    const timer = window.setTimeout(expire, Math.max(0, Date.parse(plan.expiresAt) - Date.now()))
    return () => window.clearTimeout(timer)
  }, [plan])

  async function submit(check: boolean) {
    if (busy || done || inFlight.current) return
    let intent = receipt
    if (!check) {
      if (!plan || !accepted || receipt) return
      if (Date.now() >= Date.parse(plan.expiresAt)) { expire(); return }
      if (receipts(api).read().some(item => item.id === id && item.schemaId === schemaId)) {
        setMessage('此根对象已有未决请求，请先查验回执。'); return
      }
      const count = plan.objectCount - retained
      intent = { schemaId, id, etag, batch, objectCount: batch ? count : plan.objectCount, linkCount: batch ? count : plan.linkCount,
        body: { idempotencyKey: crypto.randomUUID(), confirmation: plan.confirmation } }
      setPlan(undefined); setAccepted(false)
    }
    if (!intent) return
    const request = intent
    inFlight.current = true
    setBusy(check ? 'status' : 'execute'); setMessage('')
    let result: CascadeDeleteResult | undefined
    let status = 0
    let code = ''
    try {
      const method = request.batch
        ? (check ? 'cascadeDeleteBatchStatus' : 'cascadeDeleteBatch')
        : (check ? 'cascadeDeleteStatus' : 'cascadeDelete')
      result = await api[method](request.schemaId, request.id, request.etag, request.body)
    } catch (cause) {
      if (cause instanceof ApiError) { status = cause.status; code = cause.code }
    }
    inFlight.current = false
    const committed = result?.status === 'committed' && result.committed === true &&
      result.objectCount === request.objectCount && result.linkCount === request.linkCount && !result.error &&
      result.remainingObjectCount === (request.batch ? retained : undefined)
    const failed = result?.status === 'failed' && result.committed === false
    const rejected = !check && status >= 400 && status < 500 && status !== 408
    const unresolved = !committed && !failed && !rejected
    if (unresolved && !check) receipts(api).update(request, true)
    if (!unresolved && check) receipts(api).update(request, false)
    if (!alive.current) return
    setBusy('')
    if (committed) {
      const counts = `${request.objectCount} 个对象、${request.linkCount} 条关系${result?.replayed ? '（已核对原回执）' : ''}。`
      const text = request.batch
        ? `分批删除已提交，本批删除 ${counts}提交时保留 50 个对象（含根）及 49 条关系。${resume}`
        : `级联删除已提交，共删除 ${counts}`
      setDone(true); setMessage(text); setReceipt(undefined)
      onCommitted?.(text, request.batch)
    } else if (unresolved) {
      setReceipt(request)
      setMessage(result?.status === 'not_found' ? '暂未找到回执，不能据此判定删除失败。请稍后再查。'
        : check ? '回执查验未成功，请核对权限或稍后再查。' : '删除结果尚未确认，请查验回执。')
    } else {
      setReceipt(undefined)
      setMessage(failed ? `${request.batch ? '本批删除' : '级联删除'}失败，未提交。请核对权限与组合关系，重新预览后再操作。` : failure(status, code, request.batch))
    }
    if (status === 401 || status === 403) onForbidden?.(failure(status))
  }

  const sending = busy === 'execute' || busy === 'status'
  const close = () => onClose(done)
  const operation = batch ? '分批删除' : '级联删除'
  return <Dialog title={operation + (receipt || pending || done ? '回执' : '预览')} wide closeDisabled={sending} onClose={close}>
    <div className="cascade-delete">
      {busy && <p role="status">{busy === 'preview' ? '正在检查全部对象和关系…' : busy === 'execute' ? `正在提交${operation}…` : '正在查验回执…'}</p>}
      {message && <div className={done ? 'notice notice-success' : 'notice notice-error'} role={done ? 'status' : 'alert'}>{message}</div>}
      {plan && <><Plan plan={plan} batch={batch} />
        <label className="cascade-ack"><input type="checkbox" checked={accepted} onChange={event => setAccepted(event.target.checked)} />
          {batch ? `我已核对本批范围，确认仅删除末尾 ${plan.batchObjectCount} 个部件及其 ${plan.batchLinkCount} 条入边，保留根对象。后续批次须另行确认。`
            : '我已核对上述范围，确认同时删除根对象、部件及关系'}</label></>}
      {receipt && <>
        <p>根对象 <code>{receipt.schemaId}</code> / <code>{receipt.id}</code>。
          {receipt.batch && `本批申请删除 ${receipt.objectCount} 个对象、${receipt.linkCount} 条关系，保留根对象。`}</p>
        <p className="muted">查验不会再次执行删除，确认过期后仍可查验。关闭后可在数据探索中继续查验，刷新页面或退出登录将丢失本地查验凭据。
          {receipt.batch && `刷新或中断后，已提交的批次不会回滚。${resume}`}</p>
      </>}
      <div className="dialog-actions">
        <button type="button" className="button" disabled={sending} onClick={close}>{plan ? '取消删除' : '关闭'}</button>
        {plan && <button type="button" className="button query-danger" disabled={!accepted || !!busy} onClick={() => void submit(false)}><Trash2 size={15} />{batch ? '确认删除本批' : '确认级联删除'}</button>}
        {receipt && <button type="button" className="button primary" disabled={!!busy} onClick={() => void submit(true)}><RefreshCw size={15} />查验回执</button>}
        {!pending && !receipt && !plan && !busy && !done && <button type="button" className="button" onClick={() => setRefresh(value => value + 1)}>重新预览</button>}
        {offerBatch && !busy && <button type="button" className="button primary" onClick={() => setBatch(true)}>预览分批删除</button>}
      </div>
    </div>
  </Dialog>
}

export function CascadeReceipts({ api }: { api: ApiClient }) {
  const pending = useCascadeReceipts(api)
  const [selected, setSelected] = useState<Receipt>()
  return <>
    {pending.map((item, index) => <button key={index} className="button" type="button" onClick={() => setSelected(item)}>
      {item.batch ? '查验分批删除回执' : '查验级联删除回执'}{pending.length > 1 ? `（${index + 1}）` : ''}
    </button>)}
    {selected && <CascadeDeleteDialog api={api} root={selected} pending={selected} onClose={() => setSelected(undefined)} />}
  </>
}
