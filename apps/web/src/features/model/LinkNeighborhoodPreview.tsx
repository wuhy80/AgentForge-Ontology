import { useEffect, useMemo, useRef, useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { LinkNeighborhood, SchemaLink } from '../../lib/types'
import { errorMessage } from '../query/query'

export function LinkNeighborhoodPreview({ api, linkId, instanceId, direction, hierarchies, contextId }: {
  contextId?: string
  api: ApiClient; linkId: string; instanceId: string; direction: 'out' | 'in'; hierarchies: SchemaLink[]
}) {
  const [depth, setDepth] = useState(3)
  const [target, setTarget] = useState('')
  const invalidTarget = !!target && !/^[\da-f]{8}(?:-[\da-f]{4}){3}-[\da-f]{12}$/i.test(target)
  const [included, setIncluded] = useState<string[]>([])
  const choices = hierarchies.filter(item => item.linkRef.id !== linkId)
  const [result, setResult] = useState<LinkNeighborhood>()
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)
  const request = useRef<AbortController | undefined>(undefined)
  const label = direction === 'out' ? '后代' : '祖先'

  useEffect(() => () => request.current?.abort(), [])

  async function run() {
    request.current?.abort()
    const controller = new AbortController()
    request.current = controller
    setLoading(true); setResult(undefined); setError('')
    try {
      const data = await api.linkNeighborhood(linkId, instanceId, direction, depth, controller.signal, included, contextId, target || undefined)
      if (target && (!data.pathStatus || !['found', 'unreachable', 'depth_limit'].includes(data.pathStatus))) {
        throw new Error('未返回最短路径状态，请确认数据服务已支持路径查询。')
      }
      if (!controller.signal.aborted) setResult(data)
    } catch (cause) {
      if (!controller.signal.aborted) setError(errorMessage(cause))
    } finally {
      if (!controller.signal.aborted) setLoading(false)
    }
  }

  return <section aria-label={`${label}关系图`}>
    {choices.length > 0 && <fieldset className="query-aggregate-groups">
      <legend>一同遍历的关系（最多三项）</legend>
      {choices.map(item => <label key={item.linkRef.id}><input type="checkbox"
        checked={included.includes(item.linkRef.id)} disabled={loading || included.length >= 3 && !included.includes(item.linkRef.id)}
        onChange={event => {
          setIncluded(event.target.checked ? [...included, item.linkRef.id] : included.filter(id => id !== item.linkRef.id))
          setResult(undefined); setError('')
        }} /> {item.name}</label>)}
    </fieldset>}
    <div className="model-preview-toolbar neighborhood-search">
      <label>遍历层数<select className="field" value={depth} disabled={loading} onChange={(event) => {
        setDepth(Number(event.target.value)); setResult(undefined); setError('')
      }}>{Array.from({ length: 8 }, (_, i) => i + 1).map((level) => <option key={level}>{level}</option>)}</select></label>
      <label>目标记录 ID<input className="field" placeholder="选填，输入 UUID 查最短路径" value={target}
        disabled={loading} aria-invalid={invalidTarget} autoComplete="off" spellCheck={false}
        onChange={event => { setTarget(event.target.value.trim()); setResult(undefined); setError('') }} /></label>
      <button type="button" className="button subtle" disabled={loading || invalidTarget} onClick={() => void run()}>
        {target ? '查找最短路径' : `查看${label}关系图`}
      </button>
      {loading && <span role="status">正在读取关系图…</span>}
    </div>
    {invalidTarget && <p className="muted">请输入完整的目标记录 UUID，或留空浏览{label}。</p>}
    {error && <p className="notice notice-error" role="alert">{error}</p>}
    {result && <>
      <NeighborhoodSummary result={result} label={label} depth={depth} />
      {result.nodes.length > 1 && <NeighborhoodGraph result={result} hierarchies={hierarchies} />}
    </>}
  </section>
}

function NeighborhoodSummary({ result, label, depth }: { result: LinkNeighborhood; label: string; depth: number }) {
  if (result.pathStatus === 'found') return <p role="status">
    可见{label}最短路径 {result.nodes.length - 1} 跳{result.nodes.length === 1 && '，起点与终点相同'}。
  </p>
  if (result.pathStatus === 'depth_limit') return <p role="status">
    已达到 {depth} 层上限，尚未找到可见路径。{depth < 8 && '可以增加遍历层数后重试。'}
  </p>
  if (result.pathStatus === 'unreachable') return <p role="status">沿所选关系的{label}方向，没有到达目标的可见路径。</p>
  if (result.nodes.length === 1) return <p className="model-inline-empty" role="status">没有可见的{label}。</p>
  const counts = Array<number>(depth + 1).fill(0)
  for (const node of result.nodes) counts[node.depth]++
  return <div role="status" className="neighborhood-summary">
    <strong>{label}影响范围 · 直接关联 {counts[1]} 条 · 间接关联 {result.nodes.length - counts[1] - 1} 条</strong>
    <span>{counts.map((count, level) => level && count ? `第 ${level} 层 ${count} 条` : '').filter(Boolean).join(' · ')}</span>
    <span className="muted">仅统计 {depth} 层内已返回的可见记录，按最短距离去重。{result.truncated && '已达到 40 个关联节点的显示上限，统计不完整。'}</span>
  </div>
}

function NeighborhoodGraph({ result, hierarchies }: { result: LinkNeighborhood; hierarchies: SchemaLink[] }) {
  const canvas = useRef<HTMLCanvasElement>(null)
  const layers = useMemo(() => {
    const grouped = new Map<number, typeof result.nodes>()
    for (const node of result.nodes) {
      const layer = grouped.get(node.depth) ?? []
      layer.push(node)
      grouped.set(node.depth, layer)
    }
    return grouped
  }, [result.nodes])
  const labels = useMemo(() => new Map(result.nodes.map((node, index) =>
    [node.id, !index ? '起点' : result.pathStatus === 'found' && index === result.nodes.length - 1 ? '终点' : `记录 ${index}`])), [result])
  const width = layers.size * 140
  const height = Math.max(...Array.from(layers.values(), (nodes) => nodes.length)) * 44 + 16
  useEffect(() => {
    const element = canvas.current
    const ctx = element?.getContext('2d')
    if (!element || !ctx) return
    function draw(context: CanvasRenderingContext2D, target: HTMLCanvasElement) {
      const color = getComputedStyle(target).color
      const points = new Map<string, [number, number]>()
      for (const [depth, nodes] of layers) {
        nodes.forEach((node, index) => points.set(node.id, [depth * 140 + 70, index * 44 + 30]))
      }
      context.clearRect(0, 0, width, height)
      context.strokeStyle = color
      context.fillStyle = color
      context.font = '13px monospace'
      context.textAlign = 'center'
      context.textBaseline = 'middle'
      for (const edge of result.edges) {
        const start = points.get(edge.sourceId), end = points.get(edge.targetId)
        if (!start || !end) continue
        const angle = Math.atan2(end[1] - start[1], end[0] - start[0])
        const dx = Math.cos(angle), dy = Math.sin(angle)
        const inset = Math.min(49 / Math.abs(dx), 15 / Math.abs(dy))
        const x = end[0] - dx * inset, y = end[1] - dy * inset
        context.beginPath()
        context.moveTo(start[0] + dx * inset, start[1] + dy * inset)
        context.lineTo(x, y)
        context.lineTo(x - dx * 7 + dy * 4, y - dy * 7 - dx * 4)
        context.moveTo(x, y)
        context.lineTo(x - dx * 7 - dy * 4, y - dy * 7 + dx * 4)
        context.stroke()
      }
      for (const [id, [x, y]] of points) {
        context.strokeRect(x - 48, y - 14, 96, 28)
        context.fillText(labels.get(id) ?? '', x, y)
      }
    }
    draw(ctx, element)
    const observer = new MutationObserver(() => draw(ctx, element))
    observer.observe(document.documentElement, { attributes: true })
    return () => observer.disconnect()
  }, [height, labels, layers, result.edges, width])
  return <>
    <div className="table-wrap" role="region" tabIndex={0} aria-label="滚动查看关系图">
      <canvas ref={canvas} width={width} height={height} aria-hidden="true" />
    </div>
    <details><summary>查看记录标识和关系</summary>
      <ul>{result.nodes.map((node) => <li key={node.id}>{labels.get(node.id)}（第 {node.depth} 层） <code>{node.id}</code></li>)}</ul>
      <ul>{result.edges.map((edge) => <li key={`${edge.linkId ?? ''}:${edge.sourceId}:${edge.targetId}`}>{labels.get(edge.sourceId)} → {labels.get(edge.targetId)}
        {edge.linkId && ` · ${hierarchies.find(item => item.linkRef.id === edge.linkId)?.name ?? edge.linkId}`}</li>)}</ul>
    </details>
  </>
}
