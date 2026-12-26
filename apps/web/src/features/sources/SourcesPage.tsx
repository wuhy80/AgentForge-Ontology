import { useEffect, useRef, useState, type FormEvent } from 'react'
import { Check, Database, LoaderCircle, Plus, RefreshCw, Save, Unplug, Pencil, Settings2, X } from 'lucide-react'
import { ApiError, type ApiClient } from '../../lib/api'
import type { DataSource, DataSourceInput, SourceCompatibility, SourceTable, SourceTableInfo, SourceTestResult, SourceVersionOption } from '../../lib/types'
import './sources.css'
import { SourceManager } from './SourceManager'
import { SQLiteBrowser } from './SQLiteBrowser'
import { cloudEndpointIssue, cloudProvider, parseCloudConnection } from './cloud-connection'

const newSource = (): DataSourceInput => ({ name: '', driver: 'mysql', host: '', port: 3306, database: '', username: '', password: '', tlsMode: 'verify-full', enabled: true, tenantIsolation: 'column', versionPolicy: 'auto' })
const driverNames = { mysql: 'MySQL', postgresql: 'PostgreSQL' }
const statusNames = { supported: '兼容', unsupported: '暂不支持', mismatch: '版本不匹配', failed: '检查失败', pending: '待检测' }
const capabilityNames: Record<string, string> = { catalog: '目录读取', read: '实例读取', query: '数据查询', createTable: '建表', addColumn: '添加字段', createIndex: '创建索引' }

const guides = {
  'TiDB Cloud': '当前尚未适配 TiDB Cloud，请勿使用 MySQL 驱动接入。',
  Neon: '在 Connect 中关闭连接池，复制分支的 PostgreSQL 直连 URI。若实例休眠，唤醒后重试。',
  Supabase: '在 Connect 中选择 Direct connection。请确认 Data 服务所在网络能访问实例的 IPv6 或 IPv4 地址。',
  Aiven: '在服务概览中复制 PostgreSQL 或 MySQL 的 Service URI。使用实际端口，按需请部署方配置项目 CA。',
}
const grantLabels = { create: '建表', select: '读取', insert: '新增', update: '修改', delete: '删除' }

function GrantDetails({ result, driver, name }: { result: SourceTestResult; driver: DataSource['driver']; name?: string }) {
  const { grants, grantsUnavailable } = result
  if (!result.success || (!grants && !grantsUnavailable)) return null
  return <section className="source-compatibility" aria-label="账号权限预检" aria-live="polite">
    <h3>账号权限预检{name && ' · ' + name}</h3>
    {grantsUnavailable || !grants ? <p className="source-compatibility-reason">未能读取授权信息，请联系数据库管理员核对权限。</p> : <>
      <dl className="source-grants">{(Object.keys(grantLabels) as Array<keyof typeof grantLabels>).map(key =>
        <div key={key}><dt>{grantLabels[key]}</dt><dd className={grants[key] ? 'is-granted' : 'muted'}>{grants[key] ? '已检测到' : '未检测到'}</dd></div>)}</dl>
      <p className="muted">{driver === 'postgresql' ? '建表检查 public 模式。其余各项分别表示至少一张表具有相应权限，可能对应不同的表。' : '仅检查直接授予当前账号的库级权限，未计入角色、全局及单表授权。'}未执行建表或业务读写，实际操作还需核验目标表和平台权限。</p>
    </>}
  </section>
}

function CompatibilityDetails({ result, context }: { result?: SourceCompatibility; context: string }) {
  const checkedAt = result?.checkedAt ? new Date(result.checkedAt) : undefined
  const checkedLabel = checkedAt && Number.isFinite(checkedAt.getTime()) ? checkedAt.toLocaleString('zh-CN', { hour12: false }) : '尚未检查'
  return <section className="source-compatibility" aria-label="数据库版本检查">
    <div className="source-compatibility-heading"><h3>数据库版本检查</h3><span className={`badge ${result?.compatibilityStatus === 'supported' ? '' : 'muted'}`} aria-label="兼容状态">{result ? statusNames[result.compatibilityStatus] : '待检测'}</span></div>
    <p className="muted">{context}。检查结果仅适用于对应连接配置；具体操作仍需核验数据库账号权限和表结构。</p>
    <dl><div><dt>实际版本</dt><dd aria-label="实际数据库版本">{result?.serverVersion || '尚未识别'}</dd></div>
      <div><dt>连接状态</dt><dd>{result ? (result.connected ? '已连接' : '未连接') : '待检测'}</dd></div>
      <div><dt>最近检查</dt><dd>{checkedLabel}</dd></div>
      {result?.compatibilityStatus === 'supported' && <div className="source-compatibility-wide"><dt>版本适配范围</dt><dd>{result.capabilities.map((capability) => capabilityNames[capability]).filter(Boolean).join('、') || '未开放操作'}</dd></div>}
    </dl>
    {result?.message && <p className={result.compatibilityStatus === 'supported' ? 'muted' : 'source-compatibility-reason'}>{result.message}</p>}
  </section>
}

export function SourcesPage({ api, administrator, active = true }: { api: ApiClient; administrator: boolean; active?: boolean }) {
  const [sources, setSources] = useState<DataSource[]>([])
  const [versions, setVersions] = useState<SourceVersionOption[]>([])
  const [editing, setEditing] = useState<DataSource | 'new'>()
  const [managing, setManaging] = useState<DataSource>()
  const [sqlite, setSQLite] = useState(false)
  const [form, setForm] = useState<DataSourceInput>(newSource)
  const [importMessage, setImportMessage] = useState('')
  const provider = cloudProvider(form.host)
  const issue = cloudEndpointIssue(form.host, form.port, form.driver)
  const [guide, setGuide] = useState<keyof typeof guides | ''>('')
  const [diagnosis, setDiagnosis] = useState<SourceTestResult>()
  const [savedCheck, setSavedCheck] = useState<{ source: DataSource; result: SourceTestResult }>()
  const [clearPassword, setClearPassword] = useState(false)
  const [busy, setBusy] = useState('')
  const [error, setError] = useState('')
  const [message, setMessage] = useState('')
  const [revision, setRevision] = useState(0)
  const [tables, setTables] = useState<SourceTableInfo[]>([])
  const [table, setTable] = useState<SourceTable>()
  const [compatibility, setCompatibility] = useState<SourceCompatibility>()
  const [checkContext, setCheckContext] = useState('已保存配置')
  const sequence = useRef(0)

  function report(cause: unknown) {
    setError(cause instanceof Error ? cause.message : '数据源操作失败。')
    if (cause instanceof ApiError && (cause.status === 401 || cause.status === 403)) {
      setSQLite(false)
      setSavedCheck(undefined); setDiagnosis(undefined)
      setSources([]); setVersions([]); setEditing(undefined); setManaging(undefined); setForm(newSource()); setTables([]); setTable(undefined); setCompatibility(undefined)
    }
  }
  useEffect(() => {
    setSavedCheck(undefined); setDiagnosis(undefined)
    const controller = new AbortController()
    if (!active || !administrator) {
      setSQLite(false)
      sequence.current++
      setBusy('')
      setForm((value) => ({ ...value, password: '' }))
      setCompatibility(undefined); setMessage('')
      return
    }
    setBusy('load'); setError('')
    Promise.all([api.listDataSources(controller.signal), api.listSourceVersions(controller.signal)]).then(([items, options]) => {
      if (!controller.signal.aborted) { setSources(items); setVersions(options) }
    }).catch((cause: unknown) => { if (!controller.signal.aborted) report(cause) })
      .finally(() => { if (!controller.signal.aborted) setBusy('') })
    return () => { controller.abort(); sequence.current++ }
  }, [api, active, administrator, revision])

  function edit(source: DataSource | 'new') {
    setGuide(''); setSavedCheck(undefined); setDiagnosis(undefined)
    setImportMessage('')
    sequence.current++
    setEditing(source); setTables([]); setTable(undefined); setClearPassword(false); setError(''); setMessage('')
    setCompatibility(source === 'new' ? undefined : source.compatibility); setCheckContext(source === 'new' ? '当前编辑配置' : '已保存配置')
    setForm(source === 'new' ? newSource() : {
      name: source.name, driver: source.driver, host: source.host ?? '', port: source.port ?? (source.driver === 'mysql' ? 3306 : 5432),
      database: source.database, channelBinding: source.channelBinding, username: source.username ?? '', password: '', tlsMode: source.tlsMode ?? 'verify-full', enabled: source.enabled, tenantIsolation: source.tenantIsolation,
      versionPolicy: source.versionPolicy ?? 'auto', expectedVersionLine: source.expectedVersionLine,
    })
  }
  function closeEditor() {
    setSavedCheck(undefined); setDiagnosis(undefined)
    sequence.current++; setEditing(undefined); setForm(newSource()); setCompatibility(undefined); setTables([]); setTable(undefined); setError(''); setMessage('')
  }
  function manage(source: DataSource) {
    closeEditor(); setManaging(source)
  }
  async function testSaved(source: DataSource) {
    if (busy) return
    setSavedCheck(undefined)
    const request = ++sequence.current
    setBusy(`test:${source.id}`); setError(''); setMessage('')
    try {
      const result = await api.testDataSource(source.id)
      if (request !== sequence.current) return
      setSavedCheck({ source, result })
      setSources((items) => items.map((item) => item.id === source.id ? { ...item, compatibility: result.compatibility } : item))
      if (result.success && result.compatibility.compatibilityStatus === 'supported') setMessage(`${source.name}：连接成功 · ${driverNames[source.driver]} ${result.serverVersion}`)
      else setError(`${source.name}：${result.compatibility.message || statusNames[result.compatibility.compatibilityStatus]}`)
    } catch (cause) { if (request === sequence.current) report(cause) }
    finally { if (request === sequence.current) setBusy('') }
  }
  function changeConnection(patch: Partial<DataSourceInput>) {
    setDiagnosis(undefined); setSavedCheck(undefined)
    setImportMessage('')
    if (patch.driver === 'mysql' || (patch.tlsMode && patch.tlsMode !== 'verify-full')) patch.channelBinding = undefined
    if (patch.host && cloudProvider(patch.host)) patch.tlsMode = 'verify-full'
    setForm((value) => ({ ...value, ...patch })); setCompatibility(undefined); setCheckContext('当前编辑配置'); setMessage(''); setError(''); setTables([]); setTable(undefined)
  }
  function input(): DataSourceInput {
    return { ...form, password: clearPassword ? '' : form.password || (editing === 'new' ? '' : undefined) }
  }
  async function save(event: FormEvent) {
    event.preventDefault()
    if (!editing || busy || issue) return
    setDiagnosis(undefined); setSavedCheck(undefined)
    const request = ++sequence.current
    setBusy('save'); setError(''); setMessage('')
    try {
      const source = editing === 'new' ? await api.createDataSource(input()) : await api.updateDataSource(editing.id, input(), editing.etag)
      if (request !== sequence.current) return
      setSources((items) => [...items.filter((item) => item.id !== source.id), source].sort((a, b) => a.name.localeCompare(b.name, 'zh-CN')))
      setEditing(source); setForm((value) => ({ ...value, password: '' })); setClearPassword(false)
      setCompatibility(source.compatibility); setCheckContext('已保存配置')
      setMessage('数据源已保存。可测试连接并查看表结构。')
    } catch (cause) { if (request === sequence.current) report(cause) }
    finally { if (request === sequence.current) setBusy('') }
  }
  async function testConnection() {
    if (!editing || busy || issue) return
    setDiagnosis(undefined); setSavedCheck(undefined)
    const request = ++sequence.current
    setBusy('test'); setError(''); setMessage('')
    setCompatibility(undefined)
    try {
      const result = editing === 'new' ? await api.testDataSourceInput(input()) : await api.testDataSource(editing.id, input(), editing.etag)
      if (request === sequence.current) {
        setDiagnosis(result)
        setCompatibility(result.compatibility); setCheckContext('当前编辑配置；测试不会保存表单')
        if (result.success && result.compatibility.compatibilityStatus === 'supported') setMessage(`当前配置检查通过 · ${driverNames[form.driver]} ${result.serverVersion}`)
        else setError(result.compatibility.message || statusNames[result.compatibility.compatibilityStatus])
      }
    } catch (cause) { if (request === sequence.current) report(cause) }
    finally { if (request === sequence.current) setBusy('') }
  }
  async function discover() {
    if (!editing || editing === 'new' || busy) return
    const request = ++sequence.current
    setBusy('tables'); setError(''); setTable(undefined)
    try { const items = await api.listSourceTables(editing.id); if (request === sequence.current) setTables(items) }
    catch (cause) { if (request === sequence.current) report(cause) }
    finally { if (request === sequence.current) setBusy('') }
  }
  async function inspect(item: SourceTableInfo) {
    if (!editing || editing === 'new' || busy) return
    const request = ++sequence.current
    setBusy('inspect'); setError(''); setTable(undefined)
    try { const result = await api.inspectSourceTable(editing.id, item.name, item.namespace); if (request === sequence.current) setTable(result) }
    catch (cause) { if (request === sequence.current) report(cause) }
    finally { if (request === sequence.current) setBusy('') }
  }
  if (administrator && managing) return <SourceManager key={managing.id} api={api} source={managing} active={active} onBack={() => { setManaging(undefined); setRevision((value) => value + 1) }} onDenied={report} />
  if (active && administrator && sqlite) return <SQLiteBrowser api={api} onBack={() => setSQLite(false)} onDenied={report} />
  return <div className="sources-page">
    {!administrator ? <div className="card empty-state"><Database size={30} /><h2>数据源由租户管理员配置</h2><p className="muted">模型编辑可选择已获授权的数据源与表列。</p></div> : <>
      {error && <div className="notice notice-error" role="alert">{error}</div>}
      {message && <div className="notice notice-success" role="status"><Check size={16} />{message}</div>}
      {savedCheck && <GrantDetails result={savedCheck.result} driver={savedCheck.source.driver} name={savedCheck.source.name} />}
      <div className="sources-layout">
        <section className="card sources-directory" aria-label="已配置的数据源"><div className="sources-panel-heading"><h2>已配置的数据源 <span className="muted">{sources.length}</span></h2><div className="sources-actions">
          <button type="button" className="button subtle" disabled={!!busy} aria-label="刷新数据源" onClick={() => setRevision((value) => value + 1)}><RefreshCw size={16} /></button>
          <button type="button" className="button subtle" disabled={!!busy} onClick={() => setSQLite(true)}><Database size={16} />浏览 SQLite</button>
          <button type="button" className="button primary" disabled={!!busy} onClick={() => edit('new')}><Plus size={16} />添加数据源</button>
        </div></div>
          <div className="table-wrap"><table className="sources-list"><thead><tr><th>数据源名称</th><th>类型</th><th>主机 / 端口</th><th>数据库</th><th>版本 / 兼容状态</th><th>状态</th><th>操作</th></tr></thead><tbody>
            {!sources.length ? <tr><td colSpan={7} className="sources-list-empty">{busy === 'load' ? '正在读取…' : '尚未配置数据源，点击“添加数据源”开始。'}</td></tr> : sources.map((source) => <tr key={source.id} className={editing !== 'new' && editing?.id === source.id ? 'is-active' : ''}>
              <td><strong>{source.name}</strong></td><td>{driverNames[source.driver]}</td><td>{source.host || '—'}:{source.port || (source.driver === 'mysql' ? 3306 : 5432)}</td><td>{source.database}</td>
              <td>{source.compatibility?.serverVersion || '版本待识别'} · {source.compatibility ? statusNames[source.compatibility.compatibilityStatus] : '待检测'}</td><td><span className={`badge ${source.enabled ? '' : 'muted'}`}>{source.enabled ? '启用' : '停用'}</span></td>
              <td><div className="sources-row-actions"><button type="button" className="button subtle" disabled={!!busy || !source.enabled} onClick={() => void testSaved(source)}>{busy === `test:${source.id}` ? <LoaderCircle size={14} className="spin" /> : <Unplug size={14} />}测试</button><button type="button" className="button subtle" aria-label={`编辑 ${source.name}`} disabled={!!busy} onClick={() => edit(source)}><Pencil size={14} />编辑</button><button type="button" className="button subtle" disabled={!!busy || !source.enabled} onClick={() => manage(source)}><Settings2 size={14} />管理</button></div></td>
            </tr>)}
          </tbody></table></div>
        </section>
        {editing && <section className="card sources-editor" aria-label="数据源连接配置"><div className="sources-panel-heading"><h2>{editing === 'new' ? '添加数据源' : `编辑 ${editing.name}`}</h2><button type="button" className="button subtle" disabled={!!busy} aria-label="关闭连接编辑" onClick={closeEditor}><X size={16} />收起</button></div><form onSubmit={(event) => void save(event)}>
          <fieldset disabled={!!busy} className="sources-fields">
            {editing === 'new' && <label className="sources-wide">云服务商指引
              <select className="field" aria-label="云服务商指引" value={guide} onChange={event => {
                const next = event.target.value as typeof guide
                setGuide(next)
                if (next && next !== 'TiDB Cloud' && !form.host && !form.username && !form.database && !form.password && form.versionPolicy === 'auto' && form.port === (form.driver === 'mysql' ? 3306 : 5432)) {
                  changeConnection({ driver: 'postgresql', port: 5432, tlsMode: 'verify-full' })
                }
              }}>
                <option value="">通用连接 / 手动填写</option>
                {Object.keys(guides).map(name => <option key={name}>{name}</option>)}
              </select>
              {guide && <small aria-live="polite">{guides[guide]}{guide !== 'TiDB Cloud' && ' 请核对主机与端口，测试当前配置后再保存。'}{provider && provider !== guide ? '已填主机与所选服务商不一致，请核对。' : ''}</small>}
            </label>}
            {editing === 'new' && <label className="sources-wide">云数据库连接串（可选）
              <input className="field" type="password" autoComplete="off" aria-label="云数据库连接串" placeholder="粘贴 PostgreSQL 或 MySQL 直连 URI" value="" onChange={() => {}} onPaste={(event) => {
                event.preventDefault()
                const parsed = parseCloudConnection(event.clipboardData.getData('text/plain'))
                if ('error' in parsed) {
                  setImportMessage('未导入，原配置保留。' + parsed.error)
                  return
                }
                changeConnection({ ...parsed, versionPolicy: 'auto', expectedVersionLine: undefined })
                setGuide(cloudProvider(parsed.host))
                setImportMessage('已在本机解析并填入连接信息。请核对主机、填写名称并测试当前配置。')
              }} />
              <small aria-live="polite">{importMessage || '可粘贴 Neon、Supabase、Aiven 等直连地址。自动填入下方字段，校验证书与主机。'}</small>
            </label>}
            <label>数据源名称<input className="field" aria-label="数据源名称" required maxLength={128} value={form.name} onChange={(event) => setForm({ ...form, name: event.target.value })} /></label>
            <label>数据库类型<select className="field" aria-label="数据库类型" value={form.driver} onChange={(event) => { const driver = event.target.value as DataSourceInput['driver']; changeConnection({ driver, port: driver === 'mysql' ? 3306 : 5432, versionPolicy: 'auto', expectedVersionLine: undefined }) }}><option value="mysql">MySQL</option><option value="postgresql">PostgreSQL</option></select></label>
            <label>数据库版本<select className="field" aria-label="数据库版本" value={form.versionPolicy === 'pinned' ? form.expectedVersionLine ?? '' : 'auto'} onChange={(event) => changeConnection({ versionPolicy: event.target.value === 'auto' ? 'auto' : 'pinned', expectedVersionLine: event.target.value === 'auto' ? undefined : event.target.value })}><option value="auto">自动识别</option>{form.versionPolicy === 'pinned' && !versions.some((option) => option.driver === form.driver && option.versionLine === form.expectedVersionLine) && <option value={form.expectedVersionLine ?? ''} disabled>{form.expectedVersionLine || '未指定版本'}（未登记）</option>}{versions.filter((option) => option.driver === form.driver).map((option) => <option key={option.versionLine} value={option.versionLine} disabled={option.status !== 'supported'}>{option.label}{option.status === 'pending' ? '（待适配）' : ''}</option>)}</select><small className="muted">指定版本会核对真实服务器；自动识别也仅开放已适配范围。</small></label>
            <label>主机<input className="field" aria-label="数据库主机" required value={form.host} onChange={(event) => changeConnection({ host: event.target.value })} placeholder="数据库服务器地址" />{issue ? <small role="alert">{issue}</small> : provider && <small>{provider} 域名 · 需部署方允许访问</small>}</label>
            <label>端口<input className="field" type="number" aria-label="数据库端口" required min={1} max={65535} value={form.port} onChange={(event) => changeConnection({ port: Number(event.target.value) })} /></label>
            <label>数据库<input className="field" aria-label="数据库名称" required value={form.database} onChange={(event) => changeConnection({ database: event.target.value })} /></label>
            <label>用户名<input className="field" aria-label="数据库用户名" autoComplete="off" required value={form.username} onChange={(event) => changeConnection({ username: event.target.value })} /></label>
            <label>密码<input className="field" aria-label="数据库密码" type="password" autoComplete="new-password" value={form.password ?? ''} disabled={!!busy || clearPassword} placeholder={editing !== 'new' && editing.passwordSet ? '已保存；留空保留原密码' : '连接密码'} onChange={(event) => changeConnection({ password: event.target.value })} /></label>
            <label>TLS<select className="field" aria-label="连接加密" disabled={(!!provider || form.channelBinding === 'require') && form.tlsMode === 'verify-full'} value={form.tlsMode} onChange={(event) => changeConnection({ tlsMode: event.target.value as DataSourceInput['tlsMode'] })}><option value="require">加密连接</option><option value="verify-full">加密并校验证书与主机</option><option value="disable">不使用 TLS（本地开发）</option></select></label>
            {form.driver === 'postgresql' && form.tlsMode === 'verify-full' && <label>通道绑定<select className="field" aria-label="PostgreSQL 通道绑定" value={form.channelBinding ?? ''} onChange={event => changeConnection({ channelBinding: event.target.value as DataSourceInput['channelBinding'] })}>
              {!form.channelBinding && <option value="">驱动默认</option>}
              <option value="prefer">优先使用（prefer）</option><option value="require">必须使用（require）</option>
            </select><small>选择“必须使用”时，服务器须支持 SCRAM-SHA-256-PLUS。</small></label>}
            <label className="sources-wide">租户数据隔离<select className="field" aria-label="租户数据隔离" value={form.tenantIsolation} onChange={(event) => changeConnection({ tenantIsolation: event.target.value as DataSourceInput['tenantIsolation'] })}><option value="column">共享数据库，模型指定租户列</option><option value="dedicated">此数据库专属于当前租户</option></select><small className="muted">{form.tenantIsolation === 'dedicated' ? '确认该数据库中的业务表仅存放当前租户数据。' : '主表和每个属性来源表都必须配置租户列，查询始终带当前租户条件。'}</small></label>
            <label className="sources-checkbox"><input type="checkbox" checked={form.enabled} onChange={(event) => setForm({ ...form, enabled: event.target.checked })} />启用数据源</label>
            {editing !== 'new' && editing.passwordSet && <label className="sources-checkbox"><input type="checkbox" checked={clearPassword} onChange={(event) => { setClearPassword(event.target.checked); changeConnection({}) }} />清空已保存密码</label>}
          </fieldset>
          <CompatibilityDetails result={compatibility} context={checkContext} />
          {diagnosis && <GrantDetails result={diagnosis} driver={form.driver} />}
          <div className="sources-editor-actions"><button className="button primary" disabled={!!busy || !!issue}><Save size={16} />{busy === 'save' ? '正在保存…' : '保存数据源'}</button><button type="button" className="button" disabled={!!busy || !!issue || !form.host || !form.database || !form.username} onClick={() => void testConnection()}>{busy === 'test' ? <LoaderCircle size={16} className="spin" /> : <Unplug size={16} />}测试当前配置</button>{editing !== 'new' && <button type="button" className="button subtle" disabled={!!busy || !editing.enabled} onClick={() => void discover()}>查看数据库表</button>}</div>
        </form>
          {tables.length > 0 && <section className="sources-tables" aria-label="数据源表目录"><h3>数据库表</h3><div className="sources-table-buttons">{tables.map((item) => <button type="button" className="button subtle" disabled={!!busy} key={`${item.namespace}:${item.name}`} onClick={() => void inspect(item)}>{item.namespace}.{item.name}</button>)}</div></section>}
          {table && <section className="sources-tables" aria-label="数据源表结构"><h3>{table.namespace}.{table.name}</h3><div className="table-wrap"><table><thead><tr><th>列</th><th>数据库类型</th><th>模型类型</th><th>约束</th></tr></thead><tbody>{table.columns.map((column) => <tr key={column.name}><td>{column.name}</td><td>{column.databaseType}</td><td>{column.dataType || '暂不支持'}</td><td>{[column.primaryKey ? '主键' : '', column.nullable ? '可空' : '非空', column.generated ? '生成列' : ''].filter(Boolean).join(' · ')}</td></tr>)}</tbody></table></div></section>}
        </section>}
      </div>
    </>}
  </div>
}
