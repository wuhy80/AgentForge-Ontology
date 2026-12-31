import { useEffect, useRef, useState } from 'react'
import { Sparkles } from 'lucide-react'
import { Dialog } from '../../components/Dialog'
import { ApiError, type ApiClient } from '../../lib/api'
import type { Definition, DefinitionRecord, SchemaBundleSuggestion, SchemaSuggestion } from '../../lib/types'
import { newProperty, typeLabels } from './PropertyEditor'
import { kindLabels, MAX_SCHEMA_PROPERTIES } from './model-helpers'
import { bundleEntries, isSchemaBundle } from './schema-bundle'

export interface BundleState {
  value?: SchemaBundleSuggestion
  change: (plan?: SchemaBundleSuggestion) => void
}

type BundleContext = BundleState & {
  tenantId: string
  records: DefinitionRecord[]
  fill: (definition: Definition) => void
}

interface Props {
  bundle?: BundleContext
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
    <span className="muted">{props.bundle?.value ? '可继续选择上次生成的多模型建议。' : '描述业务需求，预览模型和属性建议。'}</span>
    {open && <SuggestionDialog {...props} close={() => setOpen(false)} />}
  </div>
}

function SuggestionDialog({ api, definition, disabled, onApply, close, bundle }: Props & { close: () => void }) {
  const [multi, setMulti] = useState(!!bundle?.value)
  const [showPlan, setShowPlan] = useState(!!bundle?.value)
  const [prompt, setPrompt] = useState('')
  const [suggestion, setSuggestion] = useState<SchemaSuggestion>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const request = useRef<AbortController | null>(null)
  const preview = useRef<HTMLHeadingElement>(null)
  useEffect(() => () => request.current?.abort(), [])
  const plan = multi && showPlan ? bundle?.value : undefined
  useEffect(() => { if (suggestion || plan) preview.current?.focus() }, [suggestion, plan])

  async function generate() {
    if (busy || disabled || !prompt.trim()) return
    const controller = new AbortController()
    request.current = controller
    setSuggestion(undefined)
    setShowPlan(false)
    setError('')
    setBusy(true)
    try {
      if (multi && bundle) {
        const result = await api.suggestSchemaBundle(prompt.trim(), controller.signal)
        if (controller.signal.aborted) return
        if (!isSchemaBundle(result)) throw new Error()
        bundle.change(result)
        setShowPlan(true)
        return
      }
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
      {bundle && <label>建议范围<select className="field" disabled={busy} value={multi ? 'bundle' : 'single'}
        onChange={event => { setMulti(event.target.value === 'bundle'); setSuggestion(undefined); setError(''); setShowPlan(!prompt) }}>
        <option value="single">单模型</option><option value="bundle">多模型</option>
      </select></label>}
      <label>业务需求<textarea className="field" rows={4} maxLength={1000} value={prompt} readOnly={busy}
        placeholder={multi ? '例如，管理图书、读者和借阅关系，图书状态分为可借、已借。' : '例如，管理图书借阅，记录书名、借阅日期和是否归还。'}
        onChange={event => { setPrompt(event.target.value); setSuggestion(undefined); setShowPlan(!event.target.value); setError('') }} /></label>
      {multi && bundle?.value && !plan && !busy && <p className="muted">生成成功后会替换上次方案。清空需求可以回看上次方案。</p>}
      {busy && <span role="status">正在生成建议…</span>}
      {error && <div className="notice notice-error" role="alert">{error}</div>}
      {plan && bundle && <>
        <h3 ref={preview} tabIndex={-1}>多模型建议</h3>
        <p className="muted">每次选择一项填入空白表单，手动保存并发布后，再新建对象模型继续选择。刷新页面会清除方案。</p>
        <BundlePreview plan={plan} context={bundle} form={definition} disabled={disabled} close={close} />
      </>}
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
      {plan && <button type="button" className="button subtle" onClick={() => { bundle?.change(); setShowPlan(false) }}>清除方案</button>}
      <button type="button" className={suggestion || plan ? 'button' : 'button primary'} disabled={busy || disabled || !prompt.trim()} onClick={generate}>
        {suggestion || plan ? '重新生成' : '生成建议'}
      </button>
      {suggestion && <button type="button" className="button primary" disabled={busy || disabled || tooMany} onClick={apply}>确认填入</button>}
    </div>
  </Dialog>
}

function BundlePreview({ plan, context, form, disabled, close }: {
  plan: SchemaBundleSuggestion; context: BundleContext; form: Definition; disabled: boolean; close: () => void
}) {
  const entries = bundleEntries(plan, form, context.records, context.tenantId)
  return <div className="schema-bundle">
    {entries.map(({ name, kind, definition, issue }) => {
      const enumeration = plan.enums.find(item => item.name === name)
      const schema = plan.schemas.find(item => item.name === name)
      const link = plan.links.find(item => item.name === name)
      return <section key={name} aria-label={name}>
        <div className="model-inline-actions">
          <span className={`badge model-kind-${kind}`}>{kindLabels[kind]}</span><strong>{name}</strong>
          <button className="button" type="button" aria-label={`填入${name}`} disabled={disabled || !definition}
            onClick={() => { if (definition) { context.fill(definition); close() } }}>填入</button>
        </div>
        {enumeration && <ul>{enumeration.items.map(item => <li key={item.code}><span>{item.label}</span><span className="muted">{item.code}</span></li>)}</ul>}
        {schema && <ul>{schema.properties.map(field => <li key={field.name}>
          <span>{field.name}</span>
          <span className="muted">{field.enumName ? '枚举 · ' + field.enumName : field.dataType === 'decimal' ? '精确小数 (18, 2)' : typeLabels[field.dataType]} · {field.required ? '必填 · 非空' : '选填 · 允许空值'}</span>
        </li>)}</ul>}
        {link && <p>{link.sourceName} → {link.targetName} · {link.cardinality}</p>}
        {issue && <p className="muted">{issue}</p>}
      </section>
    })}
  </div>
}
