import type { LinkValidity } from '../../lib/types'

// Keep microseconds in text: Date is used only for calendar/offset validation.
export function temporalTime(value: string): string {
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,6}))?(Z|[+-]\d{2}:\d{2})$/.exec(value.trim())
  if (!match) throw new Error('时间须使用带时区的 RFC3339 格式，最多六位小数。')
  const [year, month, day, hour, minute, second] = match.slice(1, 7).map(Number)
  const calendar = new Date(Date.UTC(year, month - 1, day, hour, minute, second))
  if (year < 1000 || month < 1 || month > 12 || day !== calendar.getUTCDate() || hour > 23 || minute > 59 || second > 59 ||
    match[8] !== 'Z' && (Number(match[8].slice(1, 3)) > 23 || Number(match[8].slice(4, 6)) > 59)) throw new Error('时间不合法或超出支持范围。')
  const fraction = (match[7] ?? '').padEnd(6, '0')
  const date = new Date(`${match[1]}-${match[2]}-${match[3]}T${match[4]}:${match[5]}:${match[6]}.${fraction.slice(0, 3)}${match[8]}`)
  if (!Number.isFinite(date.getTime()) || date.getUTCFullYear() < 1000 || date.getUTCFullYear() > 9999) throw new Error('时间不合法或超出支持范围。')
  return date.toISOString().replace(/\.\d{3}Z$/, `.${fraction}Z`)
}

export function linkValidity(validFrom: string, validTo: string): LinkValidity {
  const start = temporalTime(validFrom), end = validTo.trim() ? temporalTime(validTo) : ''
  if (end && start >= end) throw new Error('生效时间须早于失效时间。')
  return { validFrom: start, ...(end ? { validTo: end } : {}) }
}

export function TemporalFields({ from, to, onChange }: { from: string; to: string; onChange: (from: string, to: string) => void }) {
  return <div className="temporal-fields">
    <label className="field">生效时间<input value={from} onChange={event => onChange(event.target.value, to)} placeholder="2026-12-01T00:00:00+08:00" spellCheck={false} /></label>
    <label className="field">失效时间（可空）<input value={to} onChange={event => onChange(from, event.target.value)} placeholder="留空表示持续有效" spellCheck={false} /></label>
    <p className="muted">填写带时区的时间；包含生效时刻，不包含失效时刻。修改区间保留这条关系事实。</p>
  </div>
}

export function QueryTime({ value, onChange, disabled = false }: { value?: string; onChange: (value?: string) => void; disabled?: boolean }) {
  return <fieldset disabled={disabled} className="temporal-query">
    <label className="field">关系查询时点<select value={value === undefined ? 'current' : 'specified'} onChange={event => onChange(event.target.value === 'current' ? undefined : '')}>
      <option value="current">运行时当前</option><option value="specified">指定时点</option>
    </select></label>
    {value !== undefined && <label className="field">指定时点<input value={value} spellCheck={false} placeholder="2026-12-01T00:00:00+08:00" onChange={event => onChange(event.target.value)} /></label>}
    <p className="muted">时点仅筛选关系是否有效；对象值和访问权限仍按当前状态读取。</p>
  </fieldset>
}
