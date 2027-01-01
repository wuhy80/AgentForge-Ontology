import { useEffect, useRef, useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { InstancePath, SchemaLink } from '../../lib/types'
import { errorMessage } from '../query/query'

interface Props {
  api: ApiClient
  instanceId: string
  schemaId: string
  schemaName: string
  links: SchemaLink[]
}

interface Endpoint { name: string; links: SchemaLink[] }
interface Selection { link: SchemaLink; endpoint: Endpoint }

function supported(link: SchemaLink) {
  return link.hasStorageBinding && link.storageMode === 'managed' && !link.contextSchemaId && !link.temporal
}

export function InstancePathPreview(props: Props) {
  const [open, setOpen] = useState(false)
  if (!props.links.some(supported)) return null
  return <details className="model-preview-fields" onToggle={event => setOpen(event.currentTarget.open)}>
    <summary>跨模型最短路径</summary>
    {open && <PathSearch {...props} />}
  </details>
}

function PathSearch({ api, schemaId, schemaName, instanceId, links }: Props) {
  const [direction, setDirection] = useState<'out' | 'in'>(links.some(item => supported(item) && item.direction === 'out') ? 'out' : 'in')
  const [selected, setSelected] = useState<Selection[]>([])
  const [targetSchemaId, setTargetSchema] = useState('')
  const [target, setTarget] = useState('')
  const [depth, setDepth] = useState(4)
  const [busy, setBusy] = useState(false)
  const [result, setResult] = useState<InstancePath>()
  const [error, setError] = useState('')
  const request = useRef<AbortController | undefined>(undefined)
  useEffect(() => () => request.current?.abort(), [])

  const endpoints = new Map<string, Endpoint>([[schemaId, { name: schemaName, links }]])
  const chosen = new Map<string, SchemaLink>()
  for (const { link, endpoint } of selected) {
    endpoints.set(link.targetSchemaId, endpoint)
    chosen.set(link.linkRef.id, link)
  }
  const options = [...endpoints].flatMap(([id, data]) => data.links.filter(link =>
    supported(link) && link.direction === direction && link.sourceSchemaId === id && !chosen.has(link.linkRef.id)))
  const invalid = !!target && !/^[\da-f]{8}(?:-[\da-f]{4}){3}-[\da-f]{12}$/i.test(target)

  function clear() { setResult(undefined); setError('') }

  async function execute(action: (signal: AbortSignal) => Promise<void>) {
    request.current?.abort()
    const controller = new AbortController()
    request.current = controller
    clear(); setBusy(true)
    try {
      await action(controller.signal)
    } catch (cause) {
      if (!controller.signal.aborted) setError(errorMessage(cause))
    } finally {
      if (!controller.signal.aborted) setBusy(false)
    }
  }

  function add(id: string) {
    const link = options.find(item => item.linkRef.id === id)
    if (!link || selected.length >= 4) return
    void execute(async signal => {
      const next = link.targetSchemaId
      let endpoint = endpoints.get(next)
      if (!endpoint) {
        const [record, more] = await Promise.all([
          api.getCurrent(next, signal),
          selected.length < 3 ? api.schemaLinks(next, signal) : [],
        ])
        if (signal.aborted) return
        if (record.status !== 'active' || !record.definition.schema || record.definition.id !== next) {
          throw new Error('对象模型已改变，请刷新关联目录。')
        }
        endpoint = { name: record.definition.name, links: more }
      }
      setSelected([...selected, { link, endpoint }])
      setTargetSchema(next); setTarget('')
    })
  }

  function run() {
    const [first, ...additionalLinkIds] = chosen.keys()
    if (!first || !targetSchemaId || !target || invalid) return
    void execute(async signal => {
      const path = await api.instancePath(first, {
        schemaId, instanceId, targetSchemaId, targetInstanceId: target, direction, depth, additionalLinkIds,
      }, signal)
      if (signal.aborted) return
      const end = path.nodes.at(-1)
      if (!['found', 'depth_limit', 'unreachable'].includes(path.pathStatus) || path.truncated ||
        path.nodes[0]?.schemaId !== schemaId || path.nodes[0]?.id !== instanceId ||
        path.edges.length !== path.nodes.length - 1 || path.edges.length > depth ||
        (path.pathStatus === 'found' ? end?.schemaId !== targetSchemaId || end?.id !== target.toLowerCase() : path.edges.length !== 0) ||
        path.edges.some((edge, i) => {
          const link = chosen.get(edge.linkId)
          const from = path.nodes[i], to = path.nodes[i + 1]
          return !link || link.sourceSchemaId !== from.schemaId || link.targetSchemaId !== to.schemaId ||
            edge.sourceId !== (direction === 'out' ? from.id : to.id) || edge.targetId !== (direction === 'out' ? to.id : from.id)
        })) throw new Error('路径结果与当前选择不符，请刷新关联目录。')
      setResult(path)
    })
  }

  return <section className="instance-path" aria-label="跨模型路径查询">
    <p className="muted">从{schemaName}出发，最多选择 4 条同向的托管关系。仅支持无业务上下文、无有效时间的关系。</p>
    <div className="model-preview-toolbar neighborhood-search">
      <label>遍历方向<select className="field" value={direction} disabled={busy} onChange={event => {
        setDirection(event.target.value as 'in' | 'out'); setSelected([]); setTargetSchema(''); setTarget(''); clear()
      }}><option value="out">正向</option><option value="in">反向</option></select></label>
      <label>加入关系<select className="field" value="" disabled={busy || !options.length || selected.length === 4} onChange={event => add(event.target.value)}>
        <option value="">{selected.length === 4 ? '已选满 4 条' : options.length ? '选择要遍历的关系' : '没有更多可选关系'}</option>
        {options.map(item => <option key={item.linkRef.id} value={item.linkRef.id}>{endpoints.get(item.sourceSchemaId)?.name} · {item.name}</option>)}
      </select></label>
    </div>
    {selected.length > 0 && <>
      <div className="model-preview-toolbar">
        {selected.map(({ link, endpoint }) => <span className="badge" key={link.linkRef.id}>{endpoints.get(link.sourceSchemaId)?.name} · {link.name} → {endpoint.name}</span>)}
        <button type="button" className="button subtle" disabled={busy} onClick={() => {
          const remaining = selected.slice(0, -1)
          setSelected(remaining); setTargetSchema(remaining.at(-1)?.link.targetSchemaId ?? ''); setTarget(''); clear()
        }}>撤回上一条</button>
      </div>
      <div className="model-preview-toolbar neighborhood-search">
        <label>目标模型<select className="field" disabled={busy} value={targetSchemaId} onChange={event => {
          setTargetSchema(event.target.value); setTarget(''); clear()
        }}>{[...endpoints].map(([id, endpoint]) => <option key={id} value={id}>{endpoint.name} · {id}</option>)}</select></label>
        <label>遍历层数<select className="field" value={depth} disabled={busy} onChange={event => { setDepth(Number(event.target.value)); clear() }}>
          {Array.from({ length: 8 }, (_, i) => <option key={i}>{i + 1}</option>)}
        </select></label>
        <label>目标记录 ID<input className="field" autoComplete="off" spellCheck={false} disabled={busy} aria-invalid={invalid}
          value={target} placeholder="请输入记录 UUID" onChange={event => { setTarget(event.target.value.trim()); clear() }} /></label>
        <button type="button" className="button primary" disabled={busy || !target || invalid} onClick={run}>查找最短路径</button>
      </div>
    </>}
    {invalid && <p className="muted">请输入完整的目标记录 UUID。</p>}
    {busy && <p role="status">正在读取…</p>}
    {error && <p role="alert" className="notice notice-error">{error}</p>}
    {result && <p role="status">{result.pathStatus === 'found' ? `可见最短路径 ${result.edges.length} 跳`
      : result.pathStatus === 'depth_limit' ? `已达到 ${depth} 层上限，尚未找到可见路径。` : '沿所选关系和方向没有到达目标的可见路径。'}</p>}
    {result?.pathStatus === 'found' && <ol aria-label="路径中的记录">{result.nodes.map((node, index) =>
      <li key={`${node.schemaId}:${node.id}`}>
        {index > 0 && <span className="muted">{chosen.get(result.edges[index - 1].linkId)?.name} → </span>}
        <strong>{endpoints.get(node.schemaId)?.name}</strong> <code>{node.id}</code>
      </li>)}</ol>}
  </section>
}
