import { useEffect, useRef, useState, type ReactNode } from 'react';
import { ApiClient, ApiError } from '../../lib/api';
import type { QueryResult, SavedQuery, SavedQuerySnapshot, Values } from '../../lib/types';
import { errorMessage } from './query';

type Props = {
  api: ApiClient;
  record: SavedQuery;
  values: () => Values;
  onDenied: (message: string) => void;
  renderResult: (result: QueryResult) => ReactNode;
};

export function SavedQuerySnapshotPanel({ api, record, values, onDenied, renderResult }: Props) {
  const [info, setInfo] = useState<SavedQuerySnapshot | null>();
  const [result, setResult] = useState<{ id: string; revision: number; data: QueryResult }>();
  const [minutes, setMinutes] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const action = useRef<AbortController | undefined>(undefined);
  const status = useRef<AbortController | undefined>(undefined);
  const denial = useRef(onDenied);
  denial.current = onDenied;

  useEffect(() => {
    async function refresh() {
      if (action.current || status.current) return;
      const request = new AbortController();
      status.current = request;
      try {
        const next = await api.savedQuerySnapshot(record.id, request.signal);
        if (!request.signal.aborted) {
          setInfo(next);
          setResult(previous => previous && !next?.failed && previous.id === next?.id && previous.revision === next.resultRevision ? previous : undefined);
        }
      } catch (cause) {
        if (!request.signal.aborted) {
          setResult(undefined);
          setInfo(undefined);
          setError(errorMessage(cause));
          if (cause instanceof ApiError && [401, 403, 404].includes(cause.status)) denial.current(errorMessage(cause));
        }
      } finally {
        if (status.current === request) status.current = undefined;
      }
    }
    void refresh();
    const timer = window.setInterval(() => { void refresh(); }, 15000);
    return () => {
      window.clearInterval(timer);
      status.current?.abort();
      action.current?.abort();
      status.current = undefined;
      action.current = undefined;
    };
  }, [api, record.id]);

  async function perform(operation: 'create' | 'read' | 'remove') {
    if (action.current) return;
    status.current?.abort();
    const request = new AbortController();
    action.current = request;
    setBusy(true);
    setError('');
    setResult(undefined);
    try {
      if (operation === 'create') {
        const next = await api.createSavedQuerySnapshot(record.id, values(), minutes, record.etag, request.signal);
        if (!request.signal.aborted) setInfo(next);
      } else if (info && operation === 'read') {
        const data = await api.savedQuerySnapshotResult(record.id, request.signal);
        if (!request.signal.aborted) setResult({ id: info.id, revision: info.resultRevision, data });
      } else if (info) {
        await api.deleteSavedQuerySnapshot(record.id, info.id, request.signal);
        if (!request.signal.aborted) setInfo(null);
      }
    } catch (cause) {
      if (!request.signal.aborted) {
        setError(errorMessage(cause));
        if (cause instanceof ApiError && [401, 403, 404].includes(cause.status)) denial.current(errorMessage(cause));
      }
    } finally {
      if (!request.signal.aborted) setBusy(false);
      if (action.current === request) action.current = undefined;
    }
  }

  return <section className="query-saved-body" aria-label="我的查询快照">
    <h3>我的查询快照</h3>
    {info ? <>
      <p className="muted" role="status">{info.failed ? '快照暂不可读' : `结果修订 ${info.resultRevision}`} · {info.intervalMinutes ? `每 ${info.intervalMinutes} 分钟刷新` : '单次快照'} · {new Date(info.expiresAt).toLocaleString()} 到期</p>
      <div className="query-actions">
        <button type="button" className="button" disabled={busy || info.failed} onClick={() => void perform('read')}>查看快照结果</button>
        <button type="button" className="button" disabled={busy} onClick={() => void perform('remove')}>{info.intervalMinutes ? '取消订阅并删除快照' : '删除快照'}</button>
      </div>
    </> : <>
      <label className="field">快照刷新<select value={minutes} disabled={busy} onChange={event => setMinutes(Number(event.target.value))}>
        <option value={0}>仅生成一次</option><option value={1}>每分钟</option><option value={15}>每 15 分钟</option><option value={60}>每小时</option>
      </select></label>
      <p className="muted">按当前参数保存完整结果，最多 100 行、2 MiB。仅本人可读，保留至本次会话到期，最长 24 小时。</p>
      <button type="button" className="button" disabled={busy || info === undefined} onClick={() => void perform('create')}>{minutes ? '订阅查询变更' : '生成快照'}</button>
    </>}
    {error && <div className="notice notice-error" role="alert">{error}</div>}
    {result && <div aria-label="快照结果">{renderResult(result.data)}</div>}
  </section>;
}
