import { useEffect, useRef, useState } from 'react'
import { FileSpreadsheet, LoaderCircle } from 'lucide-react'
import { ApiError, type ApiClient } from '../../lib/api'
import type { DefinitionRecord, ImportPreview, ImportPreviewIssue, Property, SchemaLink } from '../../lib/types'
import { errorMessage } from './query'
import { importCellValue, initialImportColumns, prepareImportValues, type ImportColumn, type PreparedImport } from './import-preview'

export function ImportFilePanel({ api, schema, prefix, clientKeys, canLink, canTemporalLink, disabled, onPrepared }: {
  api: ApiClient; schema: DefinitionRecord; prefix: string; clientKeys?: string[]; canLink: boolean; canTemporalLink?: boolean; disabled: boolean; onPrepared: (value?: PreparedImport) => void
}) {
  const [file, setFile] = useState<File>()
  const [preview, setPreview] = useState<ImportPreview>()
  const [sheetNames, setSheetNames] = useState<string[]>([])
  const [sheetName, setSheetName] = useState('')
  const [manualSheet, setManualSheet] = useState(false)
  const [columns, setColumns] = useState<ImportColumn[]>([])
  const [links, setLinks] = useState<SchemaLink[]>([])
  const [targetFields, setTargetFields] = useState<Record<string, Property[]>>({})
  const [issues, setIssues] = useState<ImportPreviewIssue[]>([])
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [page, setPage] = useState(0)
  const [ready, setReady] = useState(false)
  const [review, setReview] = useState<PreparedImport>()
  const request = useRef<AbortController | undefined>(undefined)
  const callback = useRef(onPrepared); callback.current = onPrepared
  useEffect(() => () => request.current?.abort(), [])
  useEffect(() => {
    setSheetNames([]); setSheetName(''); setManualSheet(false)
    setFile(undefined); setPreview(undefined); setColumns([]); setIssues([]); setReady(false); setReview(undefined); setLinks([]); setTargetFields({}); setBusy(false); setError(''); callback.current(undefined)
    request.current?.abort()
    if (!canLink || schema.definition.schema?.storageBinding) return
    const controller = new AbortController()
    void api.schemaLinks(schema.definition.id, controller.signal).then(items => {
      if (!controller.signal.aborted) setLinks(items.filter(item => item.storageMode === 'managed' && item.hasStorageBinding !== false && !item.hasProperties && (!item.temporal || canTemporalLink) && !item.contextSchemaId && !item.ordered && !item.topology))
    }).catch(() => { if (!controller.signal.aborted) setLinks([]) })
    return () => controller.abort()
  }, [api, schema.definition.id, schema.etag, canLink, canTemporalLink])
  function invalidate() { setReady(false); setReview(undefined); callback.current(undefined); setIssues(preview?.issues ?? []); setError('') }
  async function load(selected: File, sheet?: string) {
    invalidate(); request.current?.abort(); const controller = new AbortController(); request.current = controller
    if (sheet === undefined) { setSheetNames([]); setManualSheet(false) }
    setSheetName(sheet ?? '')
    setFile(selected); setBusy(true); setPreview(undefined); setColumns([]); setIssues([]); setTargetFields({})
    try {
      if (!/\.(csv|xlsx)$/i.test(selected.name)) throw new Error('请选择 UTF-8 CSV 或 .xlsx 文件')
      if (selected.size > 8 * 1024 * 1024) throw new Error('文件不能超过 8 MiB')
      const next = await api.previewImportFile(schema.definition.id, schema.etag, selected, sheet, controller.signal)
      if (controller.signal.aborted) return
      if (sheet !== undefined && next.sheetName !== sheet) throw new Error('返回的工作表名称不一致，请重新选择')
      setSheetNames(next.sheetNames); setSheetName(next.sheetName); setManualSheet(false)
      setPreview(next); setColumns(initialImportColumns(next)); setIssues(next.issues); setPage(0)
    } catch (cause) {
      if (controller.signal.aborted) return
      setError(errorMessage(cause))
      if (/\.xlsx$/i.test(selected.name) && cause instanceof ApiError && cause.status === 422 &&
          ['import_empty', 'import_sheet', 'import_xlsx_invalid', 'import_row_budget', 'import_column_budget', 'import_issue_budget'].includes(cause.code)) {
        setManualSheet(true)
      }
    }
    finally { if (!controller.signal.aborted) setBusy(false) }
  }
  async function selectColumn(index: number, value: string) {
    invalidate()
    function replaceColumn(binding: ImportColumn) {
      setColumns(old => old.map((column, i) => {
        if (i === index) return binding
        return column.validity?.linkColumn === index ? {} : column
      }))
    }
    const time = /^(validFrom|validTo):(\d+)$/.exec(value)
    if (time) {
      const linkColumn = Number(time[2])
      if (!columns[linkColumn]?.link?.temporal) return
      replaceColumn({ validity: { linkColumn, bound: time[1] === 'validFrom' ? 'validFrom' : 'validTo' } })
      return
    }
    if (value.startsWith('link:')) {
      const selected = links.find(item => `link:${item.linkRef.id}:${item.direction}` === value)
      if (!selected) return
      const link = { id: selected.linkRef.id, direction: selected.direction, targetSchemaId: selected.targetSchemaId, temporal: selected.temporal }
      replaceColumn({ link })
      const signal = request.current?.signal
      try {
        if (!targetFields[link.targetSchemaId]) {
          const next = await api.queryContext({ schemaId: link.targetSchemaId, limit: 1 }, signal)
          if (signal?.aborted) return
          setTargetFields(old => ({ ...old, [link.targetSchemaId]: (next.models[0]?.fields ?? []).filter(field => !field.calculated && !field.calculation && !field.deprecated && !field.fileKind && field.dataType !== 'longtext') }))
        }
      } catch (cause) { if (!signal?.aborted) setError(errorMessage(cause)) }
    } else replaceColumn(value === 'ignore' ? { ignored: true } : { fieldId: value || undefined })
  }
  async function prepare() {
    if (!preview) return
    invalidate(); request.current?.abort(); const controller = new AbortController(); request.current = controller; setBusy(true)
    try {
      const checked = prepareImportValues(preview, columns, prefix, clientKeys)
      if (checked.issues.length) { setIssues(checked.issues); return }
      for (let column = 0; column < columns.length; column++) {
        const binding = columns[column].link
        if (!binding?.field) continue
        const values = new Map<string, ReturnType<typeof importCellValue>>()
        for (const row of preview.rows) {
          const raw = row.cells[column] ?? ''
          if (!raw) continue
          try { const value = importCellValue(binding.field, raw); values.set(JSON.stringify(value), value) }
          catch (cause) { checked.issues.push({ rowNumber: row.rowNumber, column: column + 1, code: 'invalid_match', message: errorMessage(cause) }) }
        }
        const inputs = [...values.values()], found = new Map<string, { status: string; id?: string }>()
        for (let start = 0; start < inputs.length; start += 100) {
          const batch = inputs.slice(start, start + 100)
          const response = await api.matchImportValues(binding.targetSchemaId, binding.field.id, batch, controller.signal)
          for (const item of response.matches) found.set(JSON.stringify(batch[item.index]), item)
        }
        preview.rows.forEach((row, rowIndex) => {
          const raw = row.cells[column] ?? ''
          if (!raw) return
          let match: { status: string; id?: string } | undefined
          try { match = found.get(JSON.stringify(importCellValue(binding.field!, raw))) } catch { return }
          if (match?.status !== 'matched' || !match.id) { checked.issues.push({ rowNumber: row.rowNumber, column: column + 1, code: 'match_unresolved', message: match?.status === 'ambiguous' ? '匹配到多个可见对象，请使用能唯一确定对象的字段或修正此值' : '未找到匹配的可见对象，请检查值和访问权限' }); return }
          const current = { clientKey: checked.prepared.rows[rowIndex].clientKey }, target = { id: match.id }
          checked.prepared.links[rowIndex].push({ linkId: binding.id, clientKey: `${current.clientKey}-link-${column + 1}`, source: binding.direction === 'out' ? current : target, target: binding.direction === 'out' ? target : current, ...checked.validities[rowIndex][column] })
        })
      }
      if (controller.signal.aborted) return
      setIssues(checked.issues)
      if (!checked.issues.length) { setReady(true); setReview(checked.prepared); callback.current(checked.prepared) }
    } catch (cause) { if (!controller.signal.aborted) setError(errorMessage(cause)) }
    finally { if (!controller.signal.aborted) setBusy(false) }
  }
  const blocked = disabled || busy
  const temporalColumns = columns.flatMap((column, index) => column.link?.temporal ? [index] : [])
  return <section className="import-file-panel" aria-label={`${prefix} 文件预览`}>
    <label className="field">CSV 或 Excel 文件<input type="file" accept=".csv,.xlsx,text/csv,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" disabled={blocked} onChange={event => { const selected = event.target.files?.[0]; if (selected) void load(selected) }} /></label>
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    {busy && <p role="status"><LoaderCircle className="query-spin" size={15} />正在核对文件…</p>}
    {file && sheetNames.length > 1 && <label className="field">工作表<select value={sheetName} disabled={blocked} onChange={event => void load(file, event.target.value)}>
      {sheetNames.map(name => <option key={name}>{name}</option>)}
    </select></label>}
    {file && !sheetNames.length && manualSheet && <>
      <label className="field">指定工作表名称<input value={sheetName} disabled={blocked} onChange={event => setSheetName(event.target.value)} /></label>
      <div className="query-actions"><button type="button" className="button" disabled={blocked || !sheetName} onClick={() => void load(file, sheetName)}>预览指定工作表</button></div>
    </>}
    {preview && <>
      <p className="muted"><FileSpreadsheet size={15} />{preview.sheetName || file?.name} · {preview.rows.length} 行。逐列确认用途；空单元格默认不提交。</p>
      <p className="muted">Excel 日期保留原始序列号，时间字段请改为带时区的时间文本；公式单元格请先另存为值。</p>
      {!!temporalColumns.length && <p className="muted">为每列时态关联映射生效时间。失效时间可留空，表示持续有效。</p>}
      <div className="import-column-grid">{preview.headers.map((header, index) => {
        const { fieldId, ignored, link, validity } = columns[index] ?? {}
        const selected = fieldId ?? (ignored ? 'ignore' : link ? `link:${link.id}:${link.direction}` : validity ? `${validity.bound}:${validity.linkColumn}` : '')
        const availableTimes = temporalColumns.filter(column => column !== index)
        return <fieldset key={index} disabled={blocked} className="import-column">
        <legend>第 {index + 1} 列：{header || '无表头'}</legend>
        <label className="field">导入到<select aria-label={`${prefix} 第${index + 1}列用途`} value={selected} onChange={event => void selectColumn(index, event.target.value)}><option value="">选择用途</option><option value="ignore">忽略此列</option>
          <optgroup label="对象属性">{preview.fields.map(field => <option value={field.id} key={field.id}>{field.name}</option>)}</optgroup>
          {!!links.length && <optgroup label="关联到已有对象">{links.map(link => <option key={`${link.linkRef.id}:${link.direction}`} value={`link:${link.linkRef.id}:${link.direction}`}>{link.name}{link.temporal ? '（有效时间）' : ''}</option>)}</optgroup>}
          {!!availableTimes.length && <optgroup label="关系有效时间">{availableTimes.map(column => [
            <option key={`validFrom:${column}`} value={`validFrom:${column}`}>第 {column + 1} 列关联的生效时间</option>,
            <option key={`validTo:${column}`} value={`validTo:${column}`}>第 {column + 1} 列关联的失效时间</option>,
          ])}</optgroup>}
        </select></label>
        {columns[index]?.fieldId && <label className="field">空单元格<select aria-label={`${prefix} 第${index + 1}列空值`} value={columns[index].blank ?? 'omit'} onChange={event => { invalidate(); setColumns(old => old.map((column, i) => i === index ? { ...column, blank: event.target.value as ImportColumn['blank'] } : column)) }}><option value="omit">不提交，使用默认值</option><option value="empty">空字符串</option>{preview.fields.find(field => field.id === columns[index].fieldId)?.nullable && <option value="null">空值 NULL</option>}</select></label>}
        {columns[index]?.link && <label className="field">对端匹配字段<select aria-label={`${prefix} 第${index + 1}列匹配字段`} value={columns[index].link?.field?.id ?? ''} onChange={event => { invalidate(); const field = targetFields[columns[index].link!.targetSchemaId]?.find(field => field.id === event.target.value); setColumns(old => old.map((column, i) => i === index ? { ...column, link: { ...column.link!, field } } : column)) }}><option value="">选择字段</option>{(targetFields[columns[index].link!.targetSchemaId] ?? []).map(field => <option key={field.id} value={field.id}>{field.name}</option>)}</select></label>}
      </fieldset>})}</div>
      <div className="table-wrap"><table aria-label={`${prefix} 原始数据`}><thead><tr><th>原始行</th>{preview.headers.map((header, i) => <th key={i}>{header || `列${i + 1}`}</th>)}</tr></thead><tbody>{preview.rows.slice(page * 20, page * 20 + 20).map((row, offset) => <tr key={row.rowNumber}><td>{row.rowNumber}</td>{preview.headers.map((_, column) => <td key={column}><input className="input" aria-label={`${prefix} 第${row.rowNumber}行第${column + 1}列`} value={row.cells[column] ?? ''} disabled={blocked} onChange={event => { invalidate(); setPreview({ ...preview, rows: preview.rows.map((item, i) => i === page * 20 + offset ? { ...item, cells: preview.headers.map((_, j) => j === column ? event.target.value : item.cells[j] ?? '') } : item) }) }} /></td>)}</tr>)}</tbody></table></div>
      <div className="query-actions"><button type="button" className="button subtle" disabled={blocked || page === 0} onClick={() => setPage(page - 1)}>上一页数据</button><span>第 {page + 1} / {Math.max(1, Math.ceil(preview.rows.length / 20))} 页</span><button type="button" className="button subtle" disabled={blocked || (page + 1) * 20 >= preview.rows.length} onClick={() => setPage(page + 1)}>下一页数据</button></div>
      {!!issues.length && <div role="alert" className="notice notice-error"><p>{issues.length} 处问题，修正后请重新核对。</p><ul>{issues.slice(0, 30).map((issue, i) => <li key={i}>第 {issue.rowNumber} 行，第 {issue.column} 列：{issue.message}</li>)}</ul></div>}
      <button type="button" className="button" disabled={blocked || !!preview.issues.length} onClick={() => void prepare()}>核对字段与关联</button>
      {ready && <p role="status" className="notice">字段与关联已核对，可提交此文件。修改内容后需要重新核对。</p>}
      {review?.links.some(items => items.length) && <details open className="import-link-review"><summary>关联核对：{review.links.reduce((total, items) => total + items.length, 0)} 条关联</summary>
        <p className="muted">以下显示当前数据页的匹配结果。提交和重试均使用这些对象 ID；找不到唯一对象时不会创建关联。</p>
        <div className="table-wrap"><table aria-label={`${prefix} 关联核对`}><thead><tr><th>原始行</th><th>文件列</th><th>匹配值</th><th>对端对象 ID</th>{!!temporalColumns.length && <><th>生效时间 (UTC)</th><th>失效时间 (UTC)</th></>}</tr></thead><tbody>{review.links.slice(page * 20, page * 20 + 20).flatMap((items, offset) => items.map(item => {
          const index = page * 20 + offset
          const column = columns.findIndex((_, i) => item.clientKey === `${review.rows[index].clientKey}-link-${i + 1}`)
          return <tr key={item.clientKey}><td>{review.sourceRows[index]}</td><td>{preview.headers[column]}</td><td>{preview.rows[index].cells[column]}</td><td>{item.source.id ?? item.target.id}</td>{!!temporalColumns.length && <><td>{item.validFrom}</td><td>{item.validFrom && (item.validTo ?? '持续有效')}</td></>}</tr>
        }))}</tbody></table></div>
      </details>}
    </>}
  </section>
}
