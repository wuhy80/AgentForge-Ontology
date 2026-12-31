import { useEffect, useRef, useState } from 'react'
import { Sparkles } from 'lucide-react'
import { Dialog } from '../../components/Dialog'
import { ApiError, type ApiClient } from '../../lib/api'
import type { Definition, SchemaSuggestion } from '../../lib/types'
import { newProperty, typeLabels } from './PropertyEditor'
import { MAX_SCHEMA_PROPERTIES } from './model-helpers'

interface Props {
  api: ApiClient
  definition: Definition
  disabled: boolean
  onApply: (patch: Partial<Definition>) => void
}

function normalized(name: string) { return name.trim().normalize('NFC').toLowerCase() }

export function SchemaSuggestionButton(props: Props) {
  const [open, setOpen] = useState(false)
  return <div className="model-inline-actions">
    <button type="button" className="button subtle" disabled={props.disabled} onClick={() => setOpen(true)}>
      <Sparkles size={16} />AI 辅助建模
    </button>
    <span className="muted">描述业务需求，预览模型和属性建议。</span>
    {open && <SuggestionDialog {...props} close={() => setOpen(false)} />}
  </div>
}

function SuggestionDialog({ api, definition, disabled, onApply, close }: Props & { close: () => void }) {
  const [prompt, setPrompt] = useState('')
  const [suggestion, setSuggestion] = useState<SchemaSuggestion>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const request = useRef<AbortController | null>(null)
  const preview = useRef<HTMLHeadingElement>(null)
  useEffect(() => () => request.current?.abort(), [])
  useEffect(() => { if (suggestion) preview.current?.focus() }, [suggestion])

  async function generate() {
    if (busy || disabled || !prompt.trim()) return
    const controller = new AbortController()
    request.current = controller
    setSuggestion(undefined)
    setError('')
    setBusy(true)
    try {
      const result = await api.suggestSchema(prompt.trim(), controller.signal)
      if (controller.signal.aborted) return
      if (typeof result.name !== 'string' || !result.name.trim() || !Array.isArray(result.properties) || !result.properties.length || result.properties.length > 20 ||
        !result.properties.every(field => typeof field.name === 'string' && field.name.trim() && typeof field.required === 'boolean' &&
          ['string', 'text', 'int64', 'decimal', 'boolean', 'timestamp'].includes(field.dataType)) ||
        new Set(result.properties.map(field => normalized(field.name))).size !== result.properties.length) throw new Error()
      setSuggestion(result)
    } catch (cause) {
      if (!controller.signal.aborted) setError(cause instanceof ApiError ? cause.message : '建议格式异常，请重新生成或手动建模。')
    } finally {
      if (!controller.signal.aborted) setBusy(false)
    }
  }

  const schema = definition.schema!
  const existing = schema.properties.length === 1 && JSON.stringify(schema.properties[0]) === JSON.stringify(newProperty()) ? [] : schema.properties
  const taken = new Set(existing.map(field => normalized(field.name)))
  const additions = suggestion?.properties.filter(field => !taken.has(normalized(field.name))) ?? []
  const tooMany = existing.length + additions.length > MAX_SCHEMA_PROPERTIES
  const name = definition.name || suggestion?.name
  function apply() {
    if (disabled || !suggestion || tooMany) return
    const fields = additions.map(({ name, dataType, required }) =>
      ({ ...newProperty(), name, dataType, required, nullable: !required, ...(dataType === 'decimal' ? { precision: 18, scale: 2 } : {}) }))
    onApply({ name, schema: { ...schema, properties: [...existing, ...fields] } })
    close()
  }

  return <Dialog title="AI 辅助建模" onClose={close} description="仅将下方需求发送给已配置的 AI 服务。请勿输入账号凭据或敏感业务数据。">
    <div className="schema-suggestion">
      <label>业务需求<textarea className="field" rows={4} maxLength={1000} value={prompt} readOnly={busy}
        placeholder="例如，管理图书借阅，记录书名、借阅日期和是否归还。"
        onChange={event => { setPrompt(event.target.value); setSuggestion(undefined); setError('') }} /></label>
      {busy && <span role="status">正在生成建议…</span>}
      {error && <div className="notice notice-error" role="alert">{error}</div>}
      {suggestion && <>
        <h3 ref={preview} tabIndex={-1}>填入预览 · {name}</h3>
        {definition.name && definition.name !== suggestion.name && <p>保留已填名称，未采用建议名称“{suggestion.name}”。</p>}
        <p className="muted">保留已填内容，新增 {additions.length} 个属性。确认后仍需手动保存草稿。</p>
        <ul>{suggestion.properties.map(field => <li key={field.name}>
          <span>{field.name}</span>
          <span className="muted">{taken.has(normalized(field.name)) ? '同名，保留原属性' :
            [field.dataType === 'decimal' ? '精确小数 (18, 2)' : typeLabels[field.dataType], field.required ? '必填 · 非空' : '选填 · 允许空值'].join(' · ')}</span>
        </li>)}</ul>
        {tooMany && <div role="alert" className="notice notice-error">合并后超过 {MAX_SCHEMA_PROPERTIES} 个属性，请调整需求后重新生成。</div>}
      </>}
    </div>
    <div className="dialog-actions">
      <button type="button" className="button subtle" onClick={close}>取消</button>
      <button type="button" className={suggestion ? 'button' : 'button primary'} disabled={busy || disabled || !prompt.trim()} onClick={generate}>
        {suggestion ? '重新生成' : '生成建议'}
      </button>
      {suggestion && <button type="button" className="button primary" disabled={busy || disabled || tooMany} onClick={apply}>确认填入</button>}
    </div>
  </Dialog>
}
