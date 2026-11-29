import { useEffect, useRef, useState } from 'react'
import { Dialog } from '../../components/Dialog'
import type { ApiClient } from '../../lib/api'
import type { CSVImportRepair, CSVImportRow, CSVImportSummary, DefinitionRecord } from '../../lib/types'
import { readImportRows } from './csv-import'
import { errorMessage } from './query'

const labels: Record<string, string> = { queued: '处理中', failed: '失败', canceled: '已取消', succeeded: '已完成', expired: '已过期' }

export function CSVImportDialog({ api, schema, allowCreate, intents, onClose }: {
  api: ApiClient
  schema: DefinitionRecord
  allowCreate: boolean
  intents: Map<string, string>
  onClose: () => void
}) {
  const [jobs, setJobs] = useState<CSVImportSummary[]>()
  const [repair, setRepair] = useState<(CSVImportRepair & { id: string })>()
  const [file, setFile] = useState<File>()
  const [cancel, setCancel] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [revision, refresh] = useState(0)
  const active = useRef(false)
  const schemaId = schema.definition.id
  const visible = jobs
  useEffect(() => {
    const controller = new AbortController()
    let timer: ReturnType<typeof setTimeout>
    async function load() {
      try {
        const current = await api.listCSVImports(schemaId, controller.signal)
        if (controller.signal.aborted) return
        setJobs(current)
        if (current.some((job) => job.status === 'queued')) timer = setTimeout(() => void load(), 3000)
      } catch (reason) {
        if (!controller.signal.aborted) { setJobs(undefined); setError(errorMessage(reason)) }
      }
    }
    void load()
    return () => { controller.abort(); clearTimeout(timer) }
  }, [api, revision, schemaId])

  async function run(action: () => Promise<void>) {
    if (active.current) return
    active.current = true
    setError('')
    setBusy(true)
    try { await action() }
    catch (reason) { setError(errorMessage(reason)) }
    finally { active.current = false; setBusy(false) }
  }

  async function submit() {
    if (!file) return
    if (file.size > 8 * 1024 * 1024) throw new Error('CSV 文件不能超过 8 MiB')
    const text = new TextDecoder('utf-8', { fatal: true }).decode(await file.arrayBuffer())
    const rows = readImportRows(text, schema.definition.schema!.properties)
    const schemaEtag = repair?.schemaEtag ?? schema.etag
    if (repair && rows.length !== repair.clientKeys.length) throw new Error(`修正文件须保留本块全部 ${repair.clientKeys.length} 行及其顺序`)
    const operations: CSVImportRow[] = rows.map((values, index) => ({
      schemaId, schemaEtag, operation: 'create', clientKey: repair?.clientKeys[index] ?? `row-${index + 1}`, values,
    }))
    if (repair) await api.repairCSVImport(repair.id, repair.revision, operations)
    else {
      const chunks: CSVImportRow[][] = []
      for (let start = 0; start < operations.length; start += 100) chunks.push(operations.slice(start, start + 100))
      const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(JSON.stringify(chunks)))
      const signature = Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, '0')).join('')
      const key = intents.get(signature) ?? crypto.randomUUID()
      if (intents.size >= 16 && !intents.has(signature)) throw new Error('请先核对已有未确认的导入请求')
      intents.set(signature, key)
      await api.createCSVImport(schemaId, schemaEtag, chunks, key)
      intents.delete(signature)
    }
    setFile(undefined)
    setRepair(undefined)
    refresh((value) => value + 1)
  }

  return <Dialog title="CSV 导入任务" description={schema.definition.name} onClose={() => { if (!active.current) onClose() }} wide>
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    <section aria-label="导入任务列表">
      <div className="query-actions">
        <button type="button" className="button subtle" disabled={busy} onClick={() => { setError(''); refresh((value) => value + 1) }}>刷新任务</button>
      </div>
      {!visible && !error && <p role="status">正在读取任务…</p>}
      {visible?.length === 0 && <p className="muted">此模型暂无导入任务</p>}
      {visible?.map((job) => <div className="query-instance-field" key={job.id}>
        <p>{labels[job.status] ?? job.status} · 已提交 {job.completedChunks} / {job.totalChunks} 块</p>
        <p className="muted query-lifecycle-result">{job.id}</p>
        {job.error && <p>{job.error.message}{job.error.clientKey && `（${job.error.clientKey}）`}</p>}
        <div className="query-actions">
          {['queued', 'failed'].includes(job.status) && (cancel === job.id
            ? <><button type="button" className="button query-danger" disabled={busy} onClick={() => void run(async () => {
              await api.cancelCSVImport(job.id)
              setCancel('')
              if (repair?.id === job.id) { setRepair(undefined); setFile(undefined) }
              refresh((value) => value + 1)
            })}>确认取消未提交块</button><button type="button" className="button subtle" onClick={() => setCancel('')}>保留任务</button></>
            : <button type="button" className="button subtle" disabled={busy} onClick={() => setCancel(job.id)}>取消任务</button>)}
          {allowCreate && job.status === 'failed' && (job.error?.clientKey || job.error?.code === 'constraint_conflict') &&
            <button type="button" className="button subtle" disabled={busy} onClick={() => void run(async () => {
              const info = await api.getCSVImportRepair(job.id)
              if (info.schemaId !== schemaId || info.schemaEtag !== schema.etag) throw new Error('模型已变更，请取消此任务后重新导入未提交的数据')
              setFile(undefined)
              setRepair({ ...info, id: job.id })
            })}>修正失败块</button>}
        </div>
      </div>)}
    </section>
    {allowCreate && <section aria-label={repair ? '修正失败块' : '新建导入任务'}>
      <h3>{repair ? '修正失败块' : '新建导入任务'}</h3>
      <p className="muted">使用 UTF-8 CSV，表头填属性名称或 ID。空单元格不提交。</p>
      {repair && <p>仅上传失败块的 {repair.clientKeys.length} 行，保留原有顺序。已提交的块无需上传。</p>}
      <label className="field">CSV 文件<input key={repair?.id ?? 'new'} type="file" accept=".csv,text/csv" disabled={busy} onChange={(event) => setFile(event.target.files?.[0])} /></label>
      <div className="query-dialog-footer">
        {repair && <button type="button" className="button subtle" disabled={busy} onClick={() => { setRepair(undefined); setFile(undefined) }}>返回新建</button>}
        <button type="button" className="button primary" disabled={!file || busy} onClick={() => void run(submit)}>{repair ? '提交修正并继续' : '开始导入'}</button>
      </div>
    </section>}
  </Dialog>
}
