import { useEffect, useId, useState } from 'react';
import type { ApiClient } from '../../lib/api';
import type { QueryContextField, QuerySpec, SchemaLink } from '../../lib/types';
import { GroupEditor } from './QueryFilterEditor';
import { queryToEditor } from './ontologySql';
import { compileFilter, errorMessage, newGroup } from './query';

const linkKey = (link: SchemaLink) => `${link.linkRef.id}:${link.direction}`;
export const supportsRelationFilter = (link: SchemaLink, mapped: boolean) => link.hasStorageBinding !== false &&
  (mapped ? link.storageMode === 'junction' || link.storageMode === 'foreign_key' : link.storageMode === 'managed');

export function RelationFilterEditor({ api, schemaId, mapped, value, onChange }: {
  api: ApiClient;
  schemaId: string;
  mapped: boolean;
  value: QuerySpec['relation'];
  onChange: (value: QuerySpec['relation']) => void;
}) {
  const id = useId();
  const [links, setLinks] = useState<SchemaLink[]>();
  const [error, setError] = useState('');
  useEffect(() => {
    const controller = new AbortController();
    api.schemaLinks(schemaId, controller.signal).then((items) => {
      if (!controller.signal.aborted) setLinks(items.filter((item) => supportsRelationFilter(item, mapped)));
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) setError(errorMessage(cause));
    });
    return () => controller.abort();
  }, [api, schemaId, mapped]);

  if (links?.length === 0 && !value) return null;
  const selected = value ? `${value.linkId}:${value.direction}` : '';
  const unavailable = !!selected && !links?.some((link) => linkKey(link) === selected);
  const target = links?.find((link) => linkKey(link) === selected)?.targetSchemaId;
  return <div className="form-grid">
    <div className="field">
      <label htmlFor={id}>关联筛选</label>
      <select id={id} value={selected} disabled={!links && !value} onChange={(event) => {
        const link = links?.find((item) => linkKey(item) === event.target.value);
        onChange(link ? { linkId: link.linkRef.id, direction: link.direction, operator: value?.operator ?? 'exists' } : undefined);
      }}>
        <option value="">{links || error ? '不限关联' : '正在读取关联…'}</option>
        {unavailable && <option value={selected} disabled>{links || error ? '当前关联不可用' : '正在读取当前关联…'}</option>}
        {links?.map((link) => <option key={linkKey(link)} value={linkKey(link)}>{link.name}（{link.direction === 'out' ? '正向' : '反向'}）</option>)}
      </select>
    </div>
    {value && <div className="field">
      <label htmlFor={`${id}-operator`}>匹配方式</label>
      <select id={`${id}-operator`} value={value.operator} onChange={(event) => {
        onChange({ ...value, operator: event.target.value === 'not_exists' ? 'not_exists' : 'exists' });
      }}>
        <option value="exists">有可见关联</option>
        <option value="not_exists">无可见关联</option>
      </select>
    </div>}
    {error && <p role="alert" className="notice notice-error">关联读取失败：{error}</p>}
    {value && target && <NeighborCondition key={selected} api={api} target={target} value={value} onChange={onChange} />}
  </div>;
}

function NeighborCondition({ api, target, value, onChange }: {
  api: ApiClient; target: string; value: NonNullable<QuerySpec['relation']>; onChange: (value: QuerySpec['relation']) => void;
}) {
  const [fields, setFields] = useState<QueryContextField[]>([]);
  const [group, setGroup] = useState(newGroup);
  const [error, setError] = useState('');
  useEffect(() => {
    const controller = new AbortController();
    api.queryContext({ schemaId: target }, controller.signal).then((context) => {
      if (controller.signal.aborted) return;
      const model = context.models.find((entry) => entry.schemaId === target);
      if (!model) throw new Error('关联端字段当前不可用');
      const available = model.fields.filter((field) => field.filterable && !field.calculated);
      if (value.where) {
        const condition: QuerySpec = { from: { schemaId: target }, select: available.slice(0, 1).map((field) => field.id), where: value.where, page: { limit: 1 } };
        setGroup(queryToEditor(condition, { ...model, fields: available }).filter);
      }
      setFields(available);
    }).catch((cause: unknown) => {
      if (!controller.signal.aborted) setError(errorMessage(cause));
    });
    return () => controller.abort();
  }, [api, target]);
  return <fieldset className="query-neighbor-condition">
    <legend>关联端字段条件</legend>
    {fields.length > 0 && <GroupEditor group={group} properties={fields} onChange={setGroup} />}
    <div className="query-group-actions">
      <button type="button" className="button subtle" disabled={!fields.length} onClick={() => {
        try {
          const where = compileFilter(group, fields);
          onChange({ ...value, where, neighborSchemaId: where ? target : undefined });
          setError('');
        } catch (cause) {
          setError(errorMessage(cause));
        }
      }}>应用关联端条件</button>
      {value.where && <button type="button" className="button subtle" onClick={() => {
        onChange({ ...value, where: undefined, neighborSchemaId: undefined });
        setGroup(newGroup());
        setError('');
      }}>清除已应用条件</button>}
    </div>
    {value.where && <p className="muted" role="status">已应用关联端条件</p>}
    {error && <p className="notice notice-error" role="alert">{error}</p>}
  </fieldset>;
}
