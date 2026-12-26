import { useEffect, useRef, useState } from 'react'
import { ArrowLeft, RefreshCw } from 'lucide-react'
import { ApiError, type ApiClient } from '../../lib/api'

type Props = { api: ApiClient; onBack: () => void; onDenied: (cause: unknown) => void }

export function SQLiteBrowser({ api, onBack, onDenied }: Props) {
  const [sources, setSources] = useState<{ id: string; name: string }[]>([])
  const [tables, setTables] = useState<{ name: string }[]>([])
  const [id, setId] = useState('')
  const [table, setTable] = useState('')
  const [result, setResult] = useState<Awaited<ReturnType<ApiClient['previewSQLite']>>>()
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const current = useRef<AbortController | null>(null)

  async function load(source = '', name = '') {
    current.current?.abort()
    const controller = new AbortController()
    const { signal } = controller
    current.current = controller
    setLoading(true); setError(''); setResult(undefined)
    setId(source); setTable(name)
    if (!source) setSources([])
    if (!name) setTables([])
    try {
      if (!source) {
        const items = await api.listSQLiteSources(signal)
        if (!signal.aborted) setSources(items)
      } else if (!name) {
        const items = await api.listSQLiteTables(source, signal)
        if (!signal.aborted) setTables(items)
      } else {
        const rows = await api.previewSQLite(source, name, signal)
        if (!signal.aborted) setResult(rows)
      }
    } catch (cause) {
      if (signal.aborted) return
      if (cause instanceof ApiError && (cause.status === 401 || cause.status === 403)) onDenied(cause)
      else setError(cause instanceof Error ? cause.message : '无法读取 SQLite 数据源。')
    } finally {
      if (!signal.aborted) setLoading(false)
    }
  }

  useEffect(() => {
    void load()
    return () => current.current?.abort()
  }, [api])

  return <div className="sources-page">
    <nav className="source-breadcrumb" aria-label="SQLite 浏览导航">
      <button type="button" className="button subtle source-back" onClick={onBack}><ArrowLeft size={16} />返回数据源</button>
    </nav>
    <section className="card sources-directory" aria-label="SQLite 只读浏览">
      <div className="sources-panel-heading">
        <h2>SQLite <span className="badge muted">只读</span></h2>
        <button type="button" className="button subtle" onClick={() => void load()} disabled={loading}><RefreshCw size={16} />刷新目录</button>
      </div>
      {error && <div className="notice notice-error" role="alert">{error}</div>}
      {sources.length > 0 && <div className="sources-fields">
        <label>SQLite 数据源
          <select className="field" value={id} onChange={event => void load(event.target.value)}>
            <option value="" disabled>请选择数据源</option>
            {sources.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}
          </select>
        </label>
        <label>SQLite 数据表
          <select className="field" value={table} disabled={!tables.length} onChange={event => { setTable(event.target.value); setResult(undefined); setError(''); current.current?.abort(); setLoading(false) }}>
            <option value="" disabled>请选择数据表</option>
            {tables.map(item => <option key={item.name} value={item.name}>{item.name}</option>)}
          </select>
        </label>
        <div className="sources-wide sources-actions">
          <button type="button" className="button primary" disabled={!table || loading} onClick={() => void load(id, table)}>预览数据</button>
          <small className="muted">每次最多显示 50 行。</small>
        </div>
      </div>}
      {loading ? <p className="muted" role="status">正在读取…</p> : !error && !sources.length ? <p className="muted">当前租户尚无 SQLite 数据源，请联系部署管理员配置。</p>
        : !error && id && !tables.length ? <p className="muted">该数据源暂无可浏览的数据表。</p> : null}
      {result && <div className="sources-tables">
        <h3 role="status">{table} · {result.rows.length} 行{result.hasMore && '，还有更多数据'}</h3>
        <div className="table-wrap sqlite-preview" role="region" aria-label="SQLite 预览结果" tabIndex={0}>
          <table><thead><tr>{result.columns.map(column => <th key={column}>{column}</th>)}</tr></thead>
            <tbody>{result.rows.map((row, i) => <tr key={i}>{row.map((cell, j) => <td key={j}>
              {cell === null ? <em className="muted">NULL</em> : cell === '' ? <em className="muted">空字符串</em> : cell}
            </td>)}</tr>)}</tbody>
          </table>
        </div>
        {!result.rows.length && <p className="muted">表中暂无数据。</p>}
      </div>}
    </section>
  </div>
}
