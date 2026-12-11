import { useEffect, useMemo, useRef, useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { LinkNeighborhood, SchemaLink } from '../../lib/types'
import { errorMessage } from '../query/query'

export function LinkNeighborhoodPreview({ api, linkId, instanceId, direction, hierarchies, contextId }: {
  contextId?: string
  api: ApiClient; linkId: string; instanceId: string; direction: 'out' | 'in'; hierarchies: SchemaLink[]
}) {
  const [depth, setDepth] = useState(3)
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
      const data = await api.linkNeighborhood(linkId, instanceId, direction, depth, controller.signal, included, ...(contextId ? [contextId] : []))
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
    <div className="model-preview-toolbar">
      <label>遍历层数<select className="field" value={depth} disabled={loading} onChange={(event) => {
        setDepth(Number(event.target.value)); setResult(undefined); setError('')
      }}>{Array.from({ length: 8 }, (_, i) => i + 1).map((level) => <option key={level}>{level}</option>)}</select></label>
      <button type="button" className="button subtle" disabled={loading} onClick={() => void run()}>查看{label}关系图</button>
      {loading && <span role="status">正在读取关系图…</span>}
    </div>
    {error && <p className="notice notice-error" role="alert">{error}</p>}
    {result && <>
      {result.nodes.length === 1 ? <p className="model-inline-empty">没有可见的{label}。</p> : <NeighborhoodGraph result={result} hierarchies={hierarchies} />}
      {result.truncated && <p className="muted">已达到 40 个关联节点的显示上限。</p>}
    </>}
  </section>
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
  const labels = useMemo(() => new Map(result.nodes.map((node, index) => [node.id, index ? `记录 ${index}` : '起点'])), [result.nodes])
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
