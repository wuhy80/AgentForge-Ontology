import { useEffect, useRef, useState, type ReactNode } from 'react';
import { ArrowRight, FolderOpen, LoaderCircle, Pencil, Play, RefreshCw, Save, Trash2 } from 'lucide-react';
import { Dialog } from '../../components/Dialog';
import { ApiClient, ApiError } from '../../lib/api';
import type { DefinitionRecord, Property, QueryResult, SavedQuery, SavedQueryInput, SavedQuerySummary, Values } from '../../lib/types';
import { SavedQuerySnapshotPanel } from './SavedQuerySnapshotPanel';
import { SavedQueryPlan } from './SavedQueryPlan';
import { SavedQueryFieldReplacement } from './SavedQueryFieldReplacement';
import { AggregateResults } from './AggregateResults';
import { RowResults } from './RowResults';
import { ValueInput } from './InstanceDialog';
import { errorMessage, propertyValueText } from './query';
import { savedParameterValue } from './saved-query-template';

const denied = (cause: unknown) => cause instanceof ApiError && ([401, 403, 404].includes(cause.status) || ['saved_query_binding_changed', 'definition_changed', 'authorization_changed', 'unsupported_authorization', 'source_unavailable', 'field_unavailable', 'link_unavailable'].includes(cause.code));
const summary = ({ id, name, etag, createdAt, updatedAt, groupId, shared }: SavedQuerySummary): SavedQuerySummary => ({ id, name, etag, createdAt, updatedAt, groupId, shared });
type Capture = (signal: AbortSignal) => Promise<Omit<SavedQueryInput, 'name'>>;

export function SavedQueries({ api, schemas = [], capture, onDenied, children }: { api: ApiClient; schemas?: DefinitionRecord[]; capture: Capture; onDenied: (message: string) => void; children: ReactNode }) {
  const [available, setAvailable] = useState(false);
  const [fieldFilterAvailable, setFieldFilterAvailable] = useState(false);
  const [filterSchema, setFilterSchema] = useState('');
  const [filterField, setFilterField] = useState('');
  const [filterFields, setFilterFields] = useState<Property[]>([]);
  const [fieldError, setFieldError] = useState('');
  const [batchAvailable, setBatchAvailable] = useState(false);
  const [checked, setChecked] = useState<SavedQuerySummary[]>([]);
  const [batchOpen, setBatchOpen] = useState(false);
  const [replacementAvailable, setReplacementAvailable] = useState(false);
  const [replacing, setReplacing] = useState<SavedQuerySummary>();
  const [snapshotAvailable, setSnapshotAvailable] = useState(false);
  const [sharingAvailable, setSharingAvailable] = useState(false);
  const [shared, setShared] = useState(false);
  const [sharing, setSharing] = useState<SavedQuerySummary>();
  const [groups, setGroups] = useState<{ id: string; name: string }[]>([]);
  const [groupId, setGroupId] = useState('');
  const [items, setItems] = useState<SavedQuerySummary[]>([]);
  const [cursor, setCursor] = useState<string>();
  const [plan, setPlan] = useState<SavedQuery>();
  const [selected, setSelected] = useState<SavedQuery>();
  const [open, setOpen] = useState(false);
  const [dialog, setDialog] = useState<{ kind: 'save' | 'rename' | 'delete'; item?: SavedQuerySummary; record?: SavedQuery }>();
  const [name, setName] = useState('');
  const [busy, setBusy] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [uncertain, setUncertain] = useState(false);
  const controller = useRef<AbortController | undefined>(undefined);
  const listController = useRef<AbortController | undefined>(undefined);
  const sequence = useRef(0), listSequence = useRef(0);
  const latestCapture = useRef(capture); latestCapture.current = capture;
  const deniedCallback = useRef(onDenied); deniedCallback.current = onDenied;

  useEffect(() => {
    const capability = new AbortController();
    if (typeof api.dataCapabilities !== 'function') return;
    api.dataCapabilities(capability.signal).then((value) => { if (!capability.signal.aborted) { setAvailable(!!value.savedQueries); setSharingAvailable(!!value.savedQuerySharing); setSnapshotAvailable(!!value.savedQuerySnapshots); setReplacementAvailable(!!value.savedQueryFieldReplacement); setBatchAvailable(!!value.savedQueryBatchReplacement); setFieldFilterAvailable(!!value.savedQueryFieldFilter); } }).catch(() => { /* Missing capability keeps the feature closed. */ });
    return () => { capability.abort(); sequence.current++; listSequence.current++; controller.current?.abort(); listController.current?.abort(); };
  }, [api]);

  useEffect(() => {
    if (!filterSchema) return;
    const request = new AbortController();
    api.queryContext({ schemaId: filterSchema, limit: 1 }, request.signal).then((context) => {
      if (!request.signal.aborted) setFilterFields(context.models.find((model) => model.schemaId === filterSchema)?.fields ?? []);
    }).catch((cause) => {
      if (!request.signal.aborted) setFieldError(errorMessage(cause));
    });
    return () => request.abort();
  }, [api, filterSchema]);

  function authorizationChanged(message: string) {
    sequence.current++; controller.current?.abort(); setPlan(undefined); setSelected(undefined); setDialog(undefined); setBusy(false); setError(message);
    if (shared) { setItems([]); setCursor(undefined); }
    deniedCallback.current(message);
  }
  async function list(more = false, showShared = shared, field = filterField) {
    if (!more) setChecked([]);
    listController.current?.abort(); const request = new AbortController(); listController.current = request;
    const current = ++listSequence.current; setLoading(true); setError('');
    try {
      const page = !showShared && field
        ? await api.listSavedQueries(more ? cursor : undefined, request.signal, false, { definitionId: filterSchema, fieldId: field })
        : showShared ? await api.listSavedQueries(more ? cursor : undefined, request.signal, true) : await api.listSavedQueries(more ? cursor : undefined, request.signal);
      if (request.signal.aborted || current !== listSequence.current) return;
      const summaries = page.data.map(summary);
      setItems((previous) => more ? [...previous, ...summaries.filter((item) => !previous.some((entry) => entry.id === item.id))] : summaries);
      setCursor(page.hasMore ? page.nextCursor : undefined);
    } catch (cause) { if (!request.signal.aborted && current === listSequence.current) { if (denied(cause)) authorizationChanged(errorMessage(cause)); else setError(errorMessage(cause)); } }
    finally { if (!request.signal.aborted && current === listSequence.current) setLoading(false); }
  }
  async function read(item: SavedQuerySummary, purpose: 'run' | 'rename' | 'preview' = 'run') {
    controller.current?.abort(); const request = new AbortController(); controller.current = request; const current = ++sequence.current;
    setBusy(true); setError(''); setNotice(''); setPlan(undefined);
    if (purpose !== 'preview') setSelected(undefined);
    try {
      const record = await api.getSavedQuery(item.id, request.signal);
      if (request.signal.aborted || current !== sequence.current) return;
      if (purpose === 'preview') setPlan(record);
      else if (purpose === 'rename') { setDialog({ kind: 'rename', item, record }); setName(record.name); }
      else { setSelected(record); setNotice('已加载查询模板，请填写参数后点击运行。'); }
    } catch (cause) { if (!request.signal.aborted && current === sequence.current) { if (denied(cause)) authorizationChanged(errorMessage(cause)); else setError(errorMessage(cause)); } }
    finally { if (!request.signal.aborted && current === sequence.current) setBusy(false); }
  }
  async function submit() {
    if (!dialog || busy || dialog.kind !== 'delete' && !name.trim()) return;
    controller.current?.abort(); listController.current?.abort(); listSequence.current++; setLoading(false);
    const request = new AbortController(); controller.current = request; const current = ++sequence.current;
    const action = dialog; let creating = false; setBusy(true); setError(''); setNotice('');
    try {
      if (action.kind === 'delete') {
        await api.deleteSavedQuery(action.item!.id, action.item!.etag, request.signal);
        if (request.signal.aborted || current !== sequence.current) return;
        setItems((previous) => previous.filter((item) => item.id !== action.item!.id));
        if (selected?.id === action.item!.id) setSelected(undefined);
        setNotice('查询已删除。');
      } else {
        const input = action.kind === 'rename' ? { name: name.trim(), source: action.record!.source, query: action.record!.query, parameters: action.record!.parameters } : { ...await latestCapture.current(request.signal), name: name.trim() };
        if (request.signal.aborted || current !== sequence.current) return;
        creating = action.kind === 'save';
        const saved = action.kind === 'rename' ? await api.updateSavedQuery(action.record!.id, input, action.record!.etag, request.signal) : await api.createSavedQuery(input, request.signal);
        if (request.signal.aborted || current !== sequence.current) return;
        setShared(false);
        if (filterField) void list(false, false);
        else setItems((previous) => [summary(saved), ...previous.filter((item) => !item.shared && item.id !== saved.id)]);
        setSelected(saved); setUncertain(false);
        setNotice(action.kind === 'rename' ? '查询名称已更新。' : '查询模板已保存，运行参数需要重新填写。');
      }
      setDialog(undefined);
    } catch (cause) {
      if (!request.signal.aborted && current === sequence.current) {
        if (denied(cause)) { authorizationChanged(errorMessage(cause)); if (creating) { setUncertain(true); setNotice('保存可能已经提交，请先刷新目录核对结果。'); } }
        else if (cause instanceof ApiError && cause.status === 412) { setError('查询已被其他页面修改，请关闭此窗口并刷新目录后重新读取。'); }
        else if (action.kind === 'save' && cause instanceof ApiError && (cause.status === 0 || cause.status >= 500)) {
          setUncertain(true); setDialog(undefined); setError('保存结果尚未确认，请先刷新「我的查询」核对，确认未保存后再创建。');
        } else setError(errorMessage(cause));
      }
    } finally { if (!request.signal.aborted && current === sequence.current) setBusy(false); }
  }

  async function changeShare(item: SavedQuerySummary) {
    setBusy(true); setError('');
    try {
      const session = await api.getSession();
      setGroups(session.user.sessionGroups ?? []);
      setGroupId(item.groupId ?? ''); setSharing(item);
    } catch (cause) { setError(errorMessage(cause)); }
    finally { setBusy(false); }
  }
  async function saveShare() {
    if (!sharing || busy) return;
    setBusy(true); setError('');
    try {
      await api.shareSavedQuery(sharing.id, groupId, sharing.etag);
      setSharing(undefined); setSelected(undefined);
      await list();
    } catch (cause) { setError(errorMessage(cause)); }
    finally { setBusy(false); }
  }

  if (!available) return <>{children}</>;
  return <>
    <section className="card query-saved" aria-label="我的查询">
      <div className="query-section-heading"><button type="button" className="button subtle" aria-expanded={open} disabled={busy} onClick={() => { setOpen(!open); if (!open) void list(); }}><FolderOpen size={16} />我的查询</button><div className="query-actions"><button type="button" className="button" disabled={busy || !!selected || uncertain} onClick={() => { setName(''); setError(''); setDialog({ kind: 'save' }); }}><Save size={15} />保存当前查询</button>{selected && <button type="button" className="button" onClick={() => { sequence.current++; controller.current?.abort(); setSelected(undefined); setNotice(''); }}>返回编写<ArrowRight size={14} /></button>}</div></div>
      {open && <div className="query-saved-list">{sharingAvailable && <div className="query-actions">
        <button type="button" className="button subtle" disabled={busy} aria-pressed={!shared} onClick={() => { setShared(false); setItems([]); void list(false, false); }}>我保存的</button>
        <button type="button" className="button subtle" disabled={busy} aria-pressed={shared} onClick={() => { setShared(true); setItems([]); void list(false, true); }}>共享给我的</button>
      </div>}
      {fieldFilterAvailable && !shared && <div className="query-actions query-saved-filters">
        <label className="field">引用模型 <select value={filterSchema} disabled={busy} onChange={(event) => {
          setFilterSchema(event.target.value); setFilterField(''); setFilterFields([]); setFieldError('');
          setItems([]); setCursor(undefined); void list(false, false, '');
        }}>
          <option value="">请选择模型</option>
          {schemas.map(({ definition }) => <option key={definition.id} value={definition.id}>{definition.name}</option>)}
        </select></label>
        <label className="field">引用字段 <select value={filterField} disabled={busy || !filterFields.length} onChange={(event) => {
          setFilterField(event.target.value); setItems([]); setCursor(undefined); void list(false, false, event.target.value);
        }}>
          <option value="">全部查询</option>
          {filterFields.map((field) => <option key={field.id} value={field.id}>{field.name}</option>)}
        </select></label>
        {fieldError && <p role="alert">{fieldError}</p>}
      </div>}
      <div className="query-saved-list-heading"><p className="muted">保存查询结构与参数声明；加载后由当前用户权限重新校验。</p><button type="button" className="button subtle" disabled={loading || busy} onClick={() => void list()}><RefreshCw size={14} />{shared ? '刷新共享查询' : '刷新我的查询'}</button></div>{loading && !items.length && <p className="muted">正在读取查询目录…</p>}{!loading && !items.length && <p className="muted">{filterField && !shared ? '没有引用此字段的保存查询。' : '还没有保存的查询。'}</p>}{batchAvailable && !shared && checked.length > 0 && <button type="button" className="button"
        disabled={busy} onClick={() => setBatchOpen(true)}>批量切换字段（{checked.length}）</button>}{items.map((item) => <div key={item.id} className="query-saved-item">{batchAvailable && !item.shared && <input type="checkbox"
        aria-label={`选中查询 ${item.name}`} checked={checked.some((entry) => entry.id === item.id)}
        disabled={busy || checked.length >= 8 && !checked.some((entry) => entry.id === item.id)}
        onChange={(event) => setChecked((previous) => event.target.checked ? [...previous, item] : previous.filter((entry) => entry.id !== item.id))} />}<button type="button" className="button subtle query-saved-name" disabled={busy} onClick={() => void read(item)}><FolderOpen size={14} />{item.name}</button><div className="query-actions">
          <button type="button" className="button subtle" aria-disabled={busy} aria-label={`预览计划 ${item.name}`} onClick={() => { if (!busy) void read(item, 'preview'); }}>预览计划</button>
          {!item.shared && <>{replacementAvailable && <button type="button" className="button subtle" disabled={busy} aria-label={`切换字段 ${item.name}`} onClick={() => setReplacing(item)}>切换字段</button>}{sharingAvailable && <button type="button" className="button subtle" disabled={busy} aria-label={`共享查询 ${item.name}`} onClick={() => void changeShare(item)}>{item.groupId ? '管理共享' : '共享'}</button>}<button type="button" className="button subtle" aria-label={`重命名查询 ${item.name}`} disabled={busy} onClick={() => void read(item, 'rename')}><Pencil size={14} />重命名</button><button type="button" className="button subtle" aria-label={`删除查询 ${item.name}`} disabled={busy} onClick={() => { setError(''); setDialog({ kind: 'delete', item }); }}><Trash2 size={14} />删除</button></>}</div></div>)}{cursor && <button type="button" className="button" disabled={loading || busy} onClick={() => void list(true)}>加载更多查询</button>}</div>}
      {uncertain && <div className="notice" role="status">请核对目录是否已保存此查询。<button type="button" className="button subtle" onClick={() => { setOpen(true); setShared(false); setFilterField(''); setItems([]); setCursor(undefined); void list(false, false, ''); }}>刷新并核对</button><button type="button" className="button subtle" onClick={() => { setUncertain(false); setError(''); }}>已核对，允许重新创建</button></div>}
    </section>
    {error && <div className="notice notice-error" role="alert">{error}</div>}{notice && <div className="notice" role="status">{notice}</div>}
    {selected && <SavedQueryRunner key={`${selected.id}:${selected.etag}`} api={api} record={selected} snapshots={snapshotAvailable} onDenied={authorizationChanged} />}
    <div hidden={!!selected} inert={busy || !!selected}>{children}</div>
    {batchOpen && checked.length > 0 && <SavedQueryFieldReplacement api={api} item={checked[0]} batch={checked}
      onClose={() => setBatchOpen(false)}
      onSaved={() => { setBatchOpen(false); setSelected(undefined); setNotice('所选查询字段已切换。'); void list(); }} />}
    {replacing && <SavedQueryFieldReplacement api={api} item={replacing} onClose={() => setReplacing(undefined)}
      onSaved={() => { setReplacing(undefined); setSelected(undefined); setNotice('查询字段已切换。'); void list(); }} />}
    {plan && <SavedQueryPlan record={plan} onClose={() => setPlan(undefined)} />}
    {sharing && <Dialog title="共享查询" onClose={() => { if (!busy) setSharing(undefined); }}>
      <label>用户组<select className="field" value={groupId} disabled={busy} onChange={(event) => setGroupId(event.target.value)}>
        <option value="">仅本人</option>
        {groupId && !groups.some((group) => group.id === groupId) && <option value={groupId}>原用户组已不可选</option>}
        {groups.map((group) => <option key={group.id} value={group.id}>{group.name}</option>)}
      </select></label>
      {error && <div className="notice notice-error" role="alert">{error}</div>}
      <div className="dialog-actions"><button type="button" className="button" disabled={busy} onClick={() => setSharing(undefined)}>取消</button><button type="button" className="button primary" disabled={busy || groupId === (sharing.groupId ?? '')} onClick={() => void saveShare()}>保存共享设置</button></div>
    </Dialog>}
    {dialog && <Dialog title={dialog.kind === 'save' ? '保存查询' : dialog.kind === 'rename' ? '重命名查询' : '删除查询'} onClose={() => { if (!busy) setDialog(undefined); }}><p className="muted">{dialog.kind === 'save' ? '保存当前查询结构；条件输入将作为参数，每次运行重新填写。' : dialog.kind === 'rename' ? '修改名称不会改变查询对象和字段绑定。' : `删除“${dialog.item?.name}”后将无法恢复。`}</p>{dialog.kind !== 'delete' && <label>查询名称<input className="field" aria-label="查询名称" autoFocus maxLength={128} value={name} onChange={(event) => setName(event.target.value)} disabled={busy} /></label>}{error && <div className="notice notice-error" role="alert">{error}</div>}<div className="dialog-actions"><button type="button" className="button" disabled={busy} onClick={() => setDialog(undefined)}>取消</button><button type="button" className="button primary" disabled={busy || dialog.kind !== 'delete' && !name.trim()} onClick={() => void submit()}>{busy ? '正在保存…' : dialog.kind === 'delete' ? '确认删除' : '确认保存'}</button></div></Dialog>}
  </>;
}

function SavedResultTable({ result, record }: { result: QueryResult; record: SavedQuery }) {
  const count = result.rowMode ? result.rows?.length : result.aggregateMode ? result.aggregateRows?.length : result.data.length;
  if (!count) return <p className="muted">没有匹配的数据。</p>;
  if (result.rowMode) return <RowResults result={result} query={record.query} />;
  if (result.aggregateMode) return <AggregateResults result={result} />;
  return <div className="table-wrap"><table className="query-data-table">
    <thead><tr>{record.query.includeSubtypes && <th>具体模型 ID</th>}{result.fields.map(field => <th key={field.id}>{field.name}</th>)}</tr></thead>
    <tbody>{result.data.map(row => <tr key={`${row.schemaId}:${row.id}`}>{record.query.includeSubtypes && <td>{row.schemaId}</td>}{result.fields.map(field =>
      <td key={field.id}>{propertyValueText(field, row.values[field.id])}</td>)}</tr>)}</tbody>
  </table></div>;
}

function SavedQueryRunner({ api, record, snapshots, onDenied }: { api: ApiClient; record: SavedQuery; snapshots: boolean; onDenied: (message: string) => void }) {
  const [fields, setFields] = useState<Property[]>([]);
  const [drafts, setDrafts] = useState<Record<string, { mode: 'missing' | 'value' | 'null'; text: string }>>({});
  const [result, setResult] = useState<QueryResult>();
  const [executed, setExecuted] = useState<{ values: Values; page: number }>();
  const [stale, setStale] = useState(false), [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [ready, setReady] = useState(false);
  const controller = useRef<AbortController | undefined>(undefined), sequence = useRef(0);
  const deniedCallback = useRef(onDenied); deniedCallback.current = onDenied;
  useEffect(() => {
    const request = new AbortController();
    const schemaIds = [...new Set(record.query.rows?.nodes.map((node) => node.schemaId) ?? [record.query.from.schemaId!])];
    Promise.all(schemaIds.map(async (schemaId) => {
      const context = await api.queryContext({ schemaId, limit: 1 }, request.signal);
      return context.models.find((item) => item.schemaId === schemaId);
    })).then((models) => { if (!request.signal.aborted) {
      if (models.some((model) => !model)) deniedCallback.current('查询模型或字段已不可用，请重新检查授权。');
      else { setFields(models.flatMap((model) => model!.fields)); setReady(true); }
    } }).catch((cause: unknown) => { if (!request.signal.aborted) { if (denied(cause)) deniedCallback.current(errorMessage(cause)); else setError(errorMessage(cause)); } });
    return () => { request.abort(); sequence.current++; controller.current?.abort(); };
  }, [api, record]);
  function change(name: string, patch: Partial<{ mode: 'missing' | 'value' | 'null'; text: string }>) {
    sequence.current++; controller.current?.abort(); setBusy(false); setStale(!!result); setError('');
    setDrafts((previous) => ({ ...previous, [name]: { ...(previous[name] ?? { mode: 'missing', text: '' }), ...patch } }));
  }
  function parameterValues(): Values {
      const values: Values = {};
      for (const parameter of record.parameters) {
        const draft = drafts[parameter.name];
        if (!draft || draft.mode === 'missing') throw new Error(`请填写参数 ${parameter.name}`);
        if (draft.mode === 'null') { if (!parameter.nullable) throw new Error(`${parameter.name} 不允许 NULL`); values[parameter.name] = null; }
        else values[parameter.name] = savedParameterValue({ ...parameter, id: parameter.name }, draft.text);
      }
      return values;
  }
  async function run(next = false) {
    if (!ready || busy) return;
    try {
      const values = next ? executed?.values ?? {} : parameterValues();
      controller.current?.abort(); const request = new AbortController(); controller.current = request; const current = ++sequence.current;
      setBusy(true); setError(''); if (result) setStale(true);
      try {
        const response = await api.executeSavedQuery(record.id, values, next ? result?.nextCursor : undefined, request.signal);
        if (request.signal.aborted || current !== sequence.current) return;
        if (!!record.query.aggregate !== !!response.aggregateMode || !!record.query.rows !== !!response.rowMode) throw new Error('查询结果形态与模板不一致');
        setResult(response); setExecuted({ values, page: next ? (executed?.page ?? 1) + 1 : 1 }); setStale(false);
      } catch (cause) { if (!request.signal.aborted && current === sequence.current) { if (denied(cause)) { setDrafts({}); setResult(undefined); setExecuted(undefined); deniedCallback.current(errorMessage(cause)); } else setError(errorMessage(cause)); } }
      finally { if (!request.signal.aborted && current === sequence.current) setBusy(false); }
    } catch (cause) { setError(errorMessage(cause)); }
  }
  const count = result?.rowMode ? result.rows?.length ?? 0 : result?.aggregateMode ? result.aggregateRows?.length ?? 0 : result?.data.length ?? 0;
  return <section className="card query-saved-runner" aria-label="已保存查询"><div className="query-section-heading"><div><FolderOpen size={17} /><h2>{record.name}</h2></div><span className="muted">按已保存的对象与字段运行</span></div><div className="query-saved-body"><p className="muted">{record.query.rows ? '关联行查询（只读，每行是一组对象匹配）' : record.query.aggregate ? '分组汇总' : '明细查询'} · 每页 {record.query.page.limit} 条</p>{record.source.text && <details><summary>查看编写来源</summary><pre className="query-saved-source">{record.source.text}</pre></details>}{record.parameters.map((parameter) => {
    const draft = drafts[parameter.name] ?? { mode: 'missing' as const, text: '' };
    const source = fields.find((field) => field.enumId && field.enumId === parameter.enumId);
    return <div className="ontology-parameter" key={parameter.name}><label htmlFor={`saved-${parameter.name}`}>{parameter.name}<small className="muted">{parameter.dataType}{parameter.array ? ' 集合' : ''}</small></label><select aria-label={`${parameter.name}参数方式`} value={draft.mode} onChange={(event) => change(parameter.name, { mode: event.target.value as typeof draft.mode })}><option value="missing">待填写</option><option value="value">填写值</option>{parameter.nullable && !parameter.array && <option value="null">显式 NULL</option>}</select><div className="ontology-parameter-value">{parameter.array ? <textarea aria-label={`${parameter.name}参数值，每行一个`} id={`saved-${parameter.name}`} disabled={draft.mode !== 'value'} value={draft.text} onChange={(event) => change(parameter.name, { text: event.target.value })} placeholder="每行一个稳定业务值，最多 100 个" /> : <ValueInput property={{ ...parameter, id: parameter.name, ...(source ? { enumValues: source.enumValues } : {}) }} allowDeprecated id={`saved-${parameter.name}`} disabled={draft.mode !== 'value'} value={draft.text} onChange={(text) => change(parameter.name, { text })} />}</div></div>;
  })}{!record.parameters.length && <p className="muted">此查询没有运行参数。</p>}</div><div className="query-run-bar"><span className="muted">每次运行按当前权限校验</span><div className="query-actions">{busy && <button type="button" className="button" onClick={() => { sequence.current++; controller.current?.abort(); setBusy(false); }}>取消查询</button>}<button type="button" className="button primary" disabled={busy || !ready} onClick={() => void run()}>{busy ? <LoaderCircle size={15} className="query-spin" /> : <Play size={15} />}运行保存查询</button></div></div>{snapshots && record.groupId && ready && <SavedQuerySnapshotPanel api={api} record={record} values={parameterValues} onDenied={onDenied} renderResult={snapshot => <SavedResultTable result={snapshot} record={record} />} />}{error && <div className="notice notice-error" role="alert">{error}</div>}{stale && result && <div className="query-stale" role="status">参数已改变或查询待确认，请重新运行。续页已停用。</div>}{result && <section className="query-saved-results" aria-label="保存查询结果"><p className="muted">本页 {count} 条</p>{<SavedResultTable result={result} record={record} />}<div className="query-result-footer"><span className="muted">第 {executed?.page} 页</span><button type="button" className="button" disabled={busy || !ready || stale || !result.hasMore || !result.nextCursor} onClick={() => void run(true)}>保存查询下一页<ArrowRight size={14} /></button></div></section>}</section>;
}
