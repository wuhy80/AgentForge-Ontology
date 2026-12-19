import type { Instance, Property, QueryResult } from '../../lib/types'
import { propertyValueText } from '../query/query'
import './composition-preview.css'

// Use only the visible projection. A page-local number distinguishes equal
// labels without turning an instance identifier into a display name.
export function compositionLabel(row: Instance, fields: Property[]) {
  for (const field of fields) {
    const value = row.values[field.id]
    if (field.dataType === 'uuid' || value == null || value === row.id) continue
    const text = propertyValueText(field, value).trim()
    if (text) return text.length > 60 ? text.slice(0, 60) + '…' : text
  }
  return '未命名记录'
}

export function CompositionPreview({ direction, origin, destination, selected, fields, result, page }: {
  direction: 'out' | 'in'
  origin: string
  destination: string
  selected: Instance
  fields: Property[]
  result: QueryResult
  page: number
}) {
  const forward = direction === 'out'
  const hasRows = result.data.length > 0
  const anchor = <div className="composition-node composition-selected">
    <span>{forward ? '整体' : '直接部件'} · {origin} · 已选</span>
    <strong>{compositionLabel(selected, fields)}</strong>
  </div>
  const neighbors = result.data.map((row, index) => <li className="composition-node" key={row.id}>
    <span>{forward ? '直接部件' : '整体'} · {destination} · 第 {index + 1} 行</span>
    <strong>{compositionLabel(row, result.fields)}</strong>
  </li>)
  return <figure className="composition-preview" aria-label="组合归属实例图">
    <figcaption>组合归属实例图<span>第 {page} 页{result.hasMore ? ' · 还有下一页' : ''}</span></figcaption>
    {!forward && hasRows && <ul>{neighbors}</ul>}
    {forward || !hasRows ? anchor : <ul className="composition-parts"><li>{anchor}</li></ul>}
    {forward && hasRows && <ul className="composition-parts">{neighbors}</ul>}
    {!hasRows && <p className="muted">{forward ? '此关系下没有可见的直接部件。' : '此关系下没有可见的所属整体。'}</p>}
  </figure>
}
