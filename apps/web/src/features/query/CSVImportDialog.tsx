import { useEffect, useRef, useState } from 'react'
import { Dialog } from '../../components/Dialog'
import { ApiError, type ApiClient } from '../../lib/api'
import type { CSVImportRepair, CSVImportRow, CSVImportSkippedRow, CSVImportSummary, DefinitionRecord } from '../../lib/types'
import { readImportRows } from './csv-import'
import { errorMessage } from './query'
import { ImportFilePanel } from './ImportFilePanel'
import { chunkPreparedImports, type PreparedImport } from './import-preview'
import type { ImportLinkCreate } from '../../lib/types'

const labels: Record<string, string> = { queued: '处理中', paused: '已暂停', pausing: '暂停中，正在核对来源回执', failed: '失败', canceling: '取消中，正在核对来源回执', expiring: '已到期，正在核对来源回执', canceled: '已取消', succeeded: '已完成', expired: '已过期' }

type ImportFile = { key: number; schemaId: string; file?: File; prepared?: PreparedImport }

export function CSVImportDialog({ api, schema, schemas, allowCreate, intents, onClose }: {
  api: ApiClient
  schema: DefinitionRecord
  schemas: DefinitionRecord[]
  allowCreate: boolean
  intents: Map<string, string>
  onClose: () => void
}) {
  const [jobs, setJobs] = useState<CSVImportSummary[]>()
  const [repair, setRepair] = useState<(CSVImportRepair & { id: string })>()
  const [skipKeys, setSkipKeys] = useState<string[] | null>(null)
  const [history, setHistory] = useState<{ id: string; rows: CSVImportSkippedRow[]; chunk: number }>()
  const [file, setFile] = useState<File>()
  const [fileRevision, setFileRevision] = useState(0)
  const [prepared, setPrepared] = useState<PreparedImport>()
  const [enhanced, setEnhanced] = useState(false)
  const [canLink, setCanLink] = useState(false)
  const [canTemporalLink, setCanTemporalLink] = useState(false)
  const [uncertainImport, setUncertainImport] = useState(false)
  const pendingImport = useRef<{ schemaId: string; schemaEtag: string; chunks: CSVImportRow[][]; links?: ImportLinkCreate[][]; key: string; signature: string; multi: boolean } | undefined>(undefined)
  const [extra, setExtra] = useState<ImportFile[]>([])
  const nextFile = useRef(0)
  const targets = schemas.filter((model) => model.definition.schema?.storageLayout === 'single')
  const [cancel, setCancel] = useState('')
  const [binding, setBinding] = useState<{ job: string; from: string; to: string; revision: number; controlRevision: number }>()
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [revision, refresh] = useState(0)
  const active = useRef(false)
  const schemaId = schema.definition.id
  const writable = schema.definition.schema?.storageBinding ? [] : (schema.definition.schema?.properties ?? [])
    .filter(field => !field.readOnly && !field.calculation && !field.fileKind)
  const sourceField = writable.find(field => field.id === binding?.from)
  const destinations = writable.filter(field => !field.deprecated && field.id !== sourceField?.id && field.dataType === sourceField?.dataType
    && field.precision === sourceField?.precision && field.scale === sourceField?.scale && field.enumId === sourceField?.enumId)
  const visible = jobs
  useEffect(() => {
    const controller = new AbortController()
    if (typeof api.dataCapabilities === 'function') void api.dataCapabilities(controller.signal).then(caps => {
      if (!controller.signal.aborted) {
        setEnhanced(caps.importPreview?.includes('csv') === true)
        setCanLink(caps.importMatches === true && caps.csvImportLinks === true)
        setCanTemporalLink(caps.csvImportTemporalLinks === true)
      }
    }).catch(() => {})
    return () => controller.abort()
  }, [api])
  useEffect(() => {
    const controller = new AbortController()
    let timer: ReturnType<typeof setTimeout>
    async function load() {
      try {
        const current = await api.listCSVImports(schemaId, controller.signal)
        if (controller.signal.aborted) return
        setJobs(current)
        setHistory((previous) => previous && current.some((job) => job.id === previous.id && job.skippedRows === previous.rows.length) ? previous : undefined)
        if (current.some((job) => ['queued', 'pausing', 'canceling', 'expiring'].includes(job.status))) timer = setTimeout(() => void load(), 3000)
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
    catch (reason) {
      if (repair && reason instanceof ApiError && reason.code === 'invalid_import_state') {
        editRepair()
        refresh((value) => value + 1)
        setError('任务状态已更新，请重新打开失败块，核对剩余记录。')
      } else setError(errorMessage(reason))
    }
    finally { active.current = false; setBusy(false) }
  }

  function editRepair(info?: CSVImportRepair & { id: string }) {
    setRepair(info)
    setFileRevision(value => value + 1)
    setFile(undefined)
    setPrepared(undefined)
    setExtra([])
    setSkipKeys(null)
  }

  async function submitFile() {
    if (pendingImport.current) {
      await sendImport(pendingImport.current)
      editRepair(); refresh(value => value + 1)
      return
    }
    if (!enhanced && !file || enhanced && !prepared) return
    let chunks: CSVImportRow[][] = []
    let linkChunks: ImportLinkCreate[][] | undefined
    if (enhanced) {
      const files = [prepared!, ...extra.map(item => item.prepared!)]
      if (files.some(item => !item)) throw new Error('请先核对每个文件的字段和关联')
      const built = chunkPreparedImports(files)
      chunks = built.chunks; linkChunks = built.links
      if (repair) {
        if (chunks.length !== 1 || chunks[0].length !== repair.clientKeys.length) throw new Error('修正文件必须保留失败块的全部行及顺序，并在同一块预算内')
        // Omit links to preserve the stored plan. An explicitly mapped empty array clears it.
        if (!files[0].hasLinkMapping && !linkChunks[0].length) linkChunks = undefined
      }
    } else for (const input of [{ schemaId, file }, ...extra]) {
      const model = input.schemaId === schemaId ? schema : targets.find((item) => item.definition.id === input.schemaId)
      if (!model || !input.file) throw new Error('请为每个文件选择目标模型和 CSV')
      if (input.file.size > 8 * 1024 * 1024) throw new Error('CSV 文件不能超过 8 MiB')
      const text = new TextDecoder('utf-8', { fatal: true }).decode(await input.file.arrayBuffer())
      const rows = readImportRows(text, model.definition.schema!.properties)
      if (repair && rows.length !== repair.clientKeys.length) throw new Error(`修正文件须保留本块全部 ${repair.clientKeys.length} 行及其顺序`)
      const operations: CSVImportRow[] = rows.map((values, index) => ({
        schemaId: input.schemaId, schemaEtag: repair?.schemaEtag ?? model.etag, operation: 'create',
        clientKey: repair?.clientKeys[index] ?? `row-${index + 1}`, values,
      }))
      for (let start = 0; start < operations.length; start += 100) chunks.push(operations.slice(start, start + 100))
      if (chunks.length > 40) throw new Error('每个任务最多 40 块，每块至多 100 行')
    }
    if (repair) await api.repairCSVImport(repair.id, repair.revision, chunks[0], linkChunks?.[0])
    else {
      const encoded = new TextEncoder().encode(JSON.stringify({ chunks, links: linkChunks }))
      if (encoded.length > 8 * 1024 * 1024 - 1024) throw new Error('导入任务的数据超过 8 MiB 请求预算')
      const digest = await crypto.subtle.digest('SHA-256', encoded)
      const signature = Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, '0')).join('')
      const key = intents.get(signature) ?? crypto.randomUUID()
      if (intents.size >= 16 && !intents.has(signature)) throw new Error('请先核对已有未确认的导入请求')
      await sendImport({ schemaId, schemaEtag: schema.etag, chunks, links: linkChunks, key, signature, multi: extra.length > 0 })
    }
    editRepair()
    refresh((value) => value + 1)
  }

  async function sendImport(input: NonNullable<typeof pendingImport.current>) {
    const replay = intents.has(input.signature)
    intents.set(input.signature, input.key)
    pendingImport.current = input
    try {
      await api.createCSVImport(input.schemaId, input.schemaEtag, input.chunks, input.key, input.multi, input.links)
      intents.delete(input.signature); pendingImport.current = undefined; setUncertainImport(false)
    } catch (reason) {
      const rejected = reason instanceof ApiError && reason.status >= 400 && reason.status < 500 &&
        reason.status !== 408 && reason.status !== 499
      setUncertainImport(!rejected)
      if (rejected) {
        pendingImport.current = undefined
        // A rejected retry may never have reached the original receipt lookup.
        // Data performs these checks only after ruling out an existing job.
        const noExistingJob = (reason.status === 429 && reason.code === 'csv_import_limit') ||
          (reason.status === 409 && reason.code === 'invalid_import_schema')
        if (!replay || noExistingJob) intents.delete(input.signature)
      }
      throw reason
    }
  }

  async function skipRows() {
    if (!repair?.canSkipRows || !skipKeys?.length) return
    await api.skipCSVImportRows(repair.id, repair.revision, repair.clientKeys.filter((key) => skipKeys.includes(key)))
    editRepair()
    refresh((value) => value + 1)
  }

  return <Dialog title={enhanced ? '文件导入任务' : 'CSV 导入任务'} description={schema.definition.name} onClose={() => { if (!active.current && !uncertainImport) onClose() }} closeDisabled={busy || uncertainImport} wide>
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    {uncertainImport && <p role="status" className="notice">提交结果尚未确认。请重试原提交，系统会复用原文件计划与幂等键核对任务。</p>}
    <section aria-label="导入任务列表">
      <div className="query-actions">
        <button type="button" className="button subtle" disabled={busy} onClick={() => { setError(''); refresh((value) => value + 1) }}>刷新任务</button>
      </div>
      {!visible && !error && <p role="status">正在读取任务…</p>}
      {visible?.length === 0 && <p className="muted">此模型暂无导入任务</p>}
      {visible?.map((job) => <div className="query-instance-field" key={job.id}>
        <p>{labels[job.status] ?? job.status} · 已处理 {job.completedChunks} / {job.totalChunks} 块{job.skippedRows ? ` · 已跳过 ${job.skippedRows} 行` : ''}</p>
        <p className="muted query-lifecycle-result">{job.id}</p>
        {job.error && <p>{job.error.message}{job.error.clientKey && `（${job.error.clientKey}）`}</p>}
        <div className="query-actions">
          {!!job.skippedRows && <button type="button" className="button subtle" disabled={busy}
            aria-expanded={history?.id === job.id} onClick={() => void run(async () => {
              if (history?.id === job.id) { setHistory(undefined); return }
              const detail = await api.getCSVImport(job.id)
              if (detail.id !== job.id || !detail.skipped?.length) throw new Error('跳过记录已变化，请刷新任务')
              setHistory({ id: job.id, rows: detail.skipped, chunk: detail.skipped[0].chunk })
            })}>{history?.id === job.id ? '收起跳过记录' : '查看跳过记录'}</button>}
          {job.controlRevision !== undefined && (job.status === 'queued' || (job.status === 'paused' && allowCreate)) &&
            <button type="button" className="button subtle" disabled={busy} onClick={() => void run(async () => {
              try { await api.setCSVImportPaused(job.id, job.status === 'queued', job.controlRevision!) }
              finally { refresh((value) => value + 1) }
            })}>{job.status === 'queued' ? '暂停导入' : '继续导入'}</button>}
          {allowCreate && job.status === 'paused' && job.revision !== undefined && job.controlRevision !== undefined && writable.length > 1 &&
            <button type="button" className="button subtle" disabled={busy} aria-expanded={binding?.job === job.id}
              onClick={() => setBinding(binding?.job === job.id ? undefined : { job: job.id, from: '', to: '', revision: job.revision!, controlRevision: job.controlRevision! })}>切换导入字段</button>}
          {['queued', 'failed', 'pausing', 'paused'].includes(job.status) && (cancel === job.id
            ? <><button type="button" className="button query-danger" disabled={busy} onClick={() => void run(async () => {
              await api.cancelCSVImport(job.id)
              setCancel('')
              if (repair?.id === job.id) editRepair()
              refresh((value) => value + 1)
            })}>确认取消未提交块</button><button type="button" className="button subtle" onClick={() => setCancel('')}>保留任务</button></>
            : <button type="button" className="button subtle" disabled={busy} onClick={() => setCancel(job.id)}>取消任务</button>)}
          {allowCreate && job.status === 'failed' && (job.error?.clientKey || job.error?.code === 'constraint_conflict') &&
            <button type="button" className="button subtle" disabled={busy} onClick={() => void run(async () => {
              const info = await api.getCSVImportRepair(job.id)
              if (info.schemaId !== schemaId) throw new Error(`请在失败块的目标模型「${targets.find((model) => model.definition.id === info.schemaId)?.definition.name ?? info.schemaId}」中打开此任务并修正`)
              if (info.schemaEtag !== schema.etag) throw new Error('模型已变更，请取消此任务后重新导入未提交的数据')
              editRepair({ ...info, id: job.id })
            })}>修正失败块</button>}
        </div>
        {binding?.job === job.id && job.status === 'paused' && <fieldset className="query-aggregate-groups" disabled={busy}>
          <legend>未提交块的字段绑定</legend>
          <p className="muted">将此模型剩余导入行中的值移到目标字段，按当前模型重新核对。任务保持暂停。</p>
          <label className="field">来源字段<select value={binding.from} onChange={event => setBinding({ ...binding, from: event.target.value, to: '' })}>
            <option value="">选择字段</option>{writable.map(field => <option key={field.id} value={field.id}>{field.name}</option>)}
          </select></label>
          <label className="field">目标字段<select value={binding.to} onChange={event => setBinding({ ...binding, to: event.target.value })}>
            <option value="">选择兼容字段</option>{destinations.map(field => <option key={field.id} value={field.id}>{field.name}</option>)}
          </select></label>
          <button type="button" className="button" disabled={!allowCreate || !binding.to} onClick={() => void run(async () => {
            try { await api.replaceCSVImportField(job.id, schemaId, schema.etag, binding.from, binding.to, binding.revision, binding.controlRevision) }
            finally { setBinding(undefined); refresh(value => value + 1) }
          })}>确认切换字段</button>
        </fieldset>}
        {history?.id === job.id && <section aria-label="跳过记录">
          <label className="field">原始块号<select value={history.chunk} onChange={(event) => setHistory({ ...history, chunk: Number(event.target.value) })}>
            {[...new Set(history.rows.map((row) => row.chunk))].map((chunk) => <option value={chunk} key={chunk}>第 {chunk} 块</option>)}
          </select></label>
          <ul className="csv-skipped-list">{history.rows.filter((row) => row.chunk === history.chunk).map((row) => <li key={row.clientKey}>{row.clientKey}</li>)}</ul>
        </section>}
      </div>)}
    </section>
    {allowCreate && <section aria-label={repair ? '修正失败块' : '新建导入任务'}>
      <h3>{repair ? '修正失败块' : '新建导入任务'}</h3>
      {repair?.canSkipRows && <fieldset className="query-aggregate-groups" disabled={busy}>
        <legend>处理方式</legend>
        <label className="query-check"><input type="radio" name="csv-repair" checked={skipKeys === null} onChange={() => setSkipKeys(null)} />上传修正文件</label>
        <label className="query-check"><input type="radio" name="csv-repair" checked={skipKeys !== null} onChange={() => { setFile(undefined); setSkipKeys([]) }} />按记录键跳过</label>
      </fieldset>}
      {repair && skipKeys !== null ? <>
        <fieldset className="query-aggregate-groups csv-skip-keys" disabled={busy}>
          <legend>选择要跳过的记录键</legend>
          {repair.clientKeys.map((key) => <label key={key} className="query-check">
            <input type="checkbox" checked={skipKeys.includes(key)} onChange={(event) => setSkipKeys(event.target.checked ? [...skipKeys, key] : skipKeys.filter((value) => value !== key))} />
            <span>{key}</span>
          </label>)}
        </fieldset>
        <p className="muted" role="status">{skipKeys.length === repair.clientKeys.length
          ? '已选中本块全部记录，本块将跳过并计入已处理块数。'
          : `已选 ${skipKeys.length} 行，剩余 ${repair.clientKeys.length - skipKeys.length} 行将按原顺序重试。`}</p>
      </> : <>
        <p className="muted">{enhanced ? '支持 UTF-8 CSV 与 Excel .xlsx，先预览并核对字段和关联，再创建持久任务。' : '使用 UTF-8 CSV，表头填属性名称或 ID。空单元格不提交。'}</p>
        {repair && <p>上传失败块中剩余的 {repair.clientKeys.length} 行，保留原有顺序。</p>}
        {!!repair?.links?.length && <p className="notice">本块含 {repair.links.length} 条待创建关联。未重新配置关联列时保留原关联；重新匹配将替换本块的关联计划。</p>}
        {enhanced ? <ImportFilePanel key={fileRevision} api={api} schema={schema} prefix="文件1" clientKeys={repair?.clientKeys} canLink={canLink} canTemporalLink={canTemporalLink} disabled={busy || uncertainImport} onPrepared={setPrepared} />
          : <label className="field">CSV 文件<input key={fileRevision} type="file" accept=".csv,text/csv" disabled={busy || uncertainImport} onChange={(event) => setFile(event.target.files?.[0])} /></label>}
        {!repair && extra.map((entry, index) => <fieldset key={entry.key} className="query-aggregate-groups" disabled={busy || uncertainImport}>
          <legend>文件 {index + 2}</legend>
          <label className="field">目标模型<select value={entry.schemaId} onChange={(event) => setExtra(extra.map((item) => item.key === entry.key ? { ...item, schemaId: event.target.value, prepared: undefined } : item))}>
            {targets.map((model) => <option key={model.definition.id} value={model.definition.id}>{model.definition.name}</option>)}
          </select></label>
          {enhanced ? <ImportFilePanel api={api} schema={targets.find(model => model.definition.id === entry.schemaId)!} prefix={`文件${index + 2}`} canLink={canLink} canTemporalLink={canTemporalLink} disabled={busy || uncertainImport} onPrepared={value => setExtra(previous => previous.map(item => item.key === entry.key ? { ...item, prepared: value } : item))} />
            : <label className="field">追加 CSV 文件<input type="file" accept=".csv,text/csv" onChange={(event) => setExtra(extra.map((item) => item.key === entry.key ? { ...item, file: event.target.files?.[0] } : item))} /></label>}
          <button type="button" className="button subtle" onClick={() => setExtra(extra.filter((item) => item.key !== entry.key))}>移除此文件</button>
        </fieldset>)}
        {!repair && targets.length > 1 && <button type="button" className="button subtle" disabled={busy || uncertainImport || extra.length >= 39} onClick={() => {
          const other = targets.find((item) => item.definition.id !== schemaId)!
          setExtra([...extra, { key: nextFile.current++, schemaId: other.definition.id }])
        }}>{enhanced ? '添加其他模型的文件' : '添加其他模型的 CSV'}</button>}
      </>}
      {!!repair?.links?.length && skipKeys === null && prepared?.hasLinkMapping && !prepared.links.some(items => items.length) &&
        <p role="alert" className="notice">已映射的关联列全部为空。提交修正将清除本块的 {repair.links.length} 条待建关联。</p>}
      <div className="query-dialog-footer">
        {repair && <button type="button" className="button subtle" disabled={busy} onClick={() => editRepair()}>返回新建</button>}
        {skipKeys !== null
          ? <button type="button" className="button primary" disabled={!skipKeys.length || busy} onClick={() => void run(skipRows)}>跳过所选行并继续</button>
          : <button type="button" className="button primary" disabled={(!uncertainImport && (enhanced ? !prepared || extra.some(item => !item.prepared) : !file || extra.some(item => !item.file))) || busy} onClick={() => void run(submitFile)}>{uncertainImport ? '重试原提交' : repair ? '提交修正并继续' : '开始导入'}</button>}
      </div>
    </section>}
  </Dialog>
}
