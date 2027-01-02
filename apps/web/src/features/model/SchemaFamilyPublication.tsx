import { useState } from 'react'
import { Check, FileCode2, LoaderCircle, RefreshCw, Search, Send } from 'lucide-react'
import { ApiError, SchemaFamilyApiError, type ApiClient } from '../../lib/api'
import type { DefinitionRecord, SchemaFamilyAncestor, SchemaFamilyMemberResult, SchemaFamilyPreview, SchemaFamilyPublication } from '../../lib/types'
import { Dialog } from '../../components/Dialog'

export type FamilyPending = { draftETag: string; planETag: string; changeKind?: string; publication?: SchemaFamilyPublication }
export const familyInProgress = (pending?: FamilyPending) => !!pending && !['succeeded', 'rejected'].includes(pending.publication?.status ?? '')
const stages: Record<string, string> = { planned: '待执行', preview: '计划已生成', registered: '已登记', preparing: '正在准备', prepare_failed: '准备未完成', prepared: '全体已准备', committed: '定义已提交', activation_pending: '等待全体激活', succeeded: '全部完成', rejected: '已拒绝', failed: '等待恢复', pending: '等待处理', ready: '已就绪' }
const stage = (value?: string) => stages[value ?? ''] ?? '等待确认'
const beforeRegistration = new Set(['schema_family_context_changed', 'schema_family_draft_required', 'schema_family_addition_unsupported', 'schema_family_change_unsupported', 'schema_family_copy_unsupported', 'schema_family_reparent_unsupported', 'schema_family_budget', 'precondition_failed', 'precondition_required', 'invalid_schema_family_request', 'publication_in_progress'])

function checkMembers(members: SchemaFamilyMemberResult[], rootId: string) {
  if (!Array.isArray(members) || !members.length || members.length > 32 || new Set(members.map(item => item.definitionId)).size !== members.length || !members.some(item => item.definitionId === rootId)
    || members.some(item => !item.definitionId || !item.name || !item.etag || !item.previousETag || item.statements && (!Array.isArray(item.statements) || item.statements.some(sql => typeof sql !== 'string')))) throw new Error('继承族响应不完整，请重新核对操作状态。')
}
function checkChangeKind(kind?: string) {
  if (kind && !['metadata-v1', 'alteration-v1', 'retirement-v1', 'removal-v1', 'copy-v1', 'abstract-v1', 'reparent-v1'].includes(kind)) throw new Error('当前工作台不支持此继承族更新类型，请升级后再核对原操作。')
}
function checkAncestors(ancestors: SchemaFamilyAncestor[] | undefined, kind?: string) {
  if (kind !== 'reparent-v1') { if (ancestors?.length) throw new Error('继承族祖先上下文与操作类型不匹配。'); return }
  if (!Array.isArray(ancestors) || !ancestors.length || ancestors.length > 16 || new Set(ancestors.map(item => item.definitionId)).size !== ancestors.length || ancestors.some(item => !item.definitionId || !item.name || !item.etag || !['old-ancestor', 'new-ancestor', 'shared-ancestor'].includes(item.role))) throw new Error('换父计划缺少完整新旧祖先证据，请重新预览。')
}

function FamilyProgress({ status }: { status: string }) {
  const finished = status === 'succeeded' ? 3 : ['committed', 'activation_pending'].includes(status) ? 2 : status === 'prepared' ? 1 : 0
  return <ol className="family-progress" aria-label="整族发布进度">
    {['准备模型', '提交定义', '统一激活'].map((label, index) => <li key={label}
      className={index < finished ? 'is-done' : ''} aria-current={index === finished ? 'step' : undefined}>
      <span>{index < finished ? <Check size={14} aria-label="已完成" /> : index + 1}</span>{label}
    </li>)}
  </ol>
}

function MemberPlans({ members, published }: { published: boolean; members: SchemaFamilyMemberResult[] }) {
  return <div className="table-wrap schema-family-members" tabIndex={0} aria-label="完整继承族影响范围"><table><thead><tr><th>受影响模型</th><th>阶段</th><th>存储变更</th></tr></thead><tbody>{members.map(member => <tr key={member.definitionId}>
    <td><strong>{member.name}</strong><small className="muted">{member.definitionId}</small></td><td>{stage(member.status || 'planned')}</td>
    <td><details><summary>{member.statements?.length ? `${member.statements.length} 条存储语句` : published ? '查看修订摘要' : '没有存储语句'}</summary>{!!member.statements?.length && <pre>{member.statements.join('\n\n')}</pre>}<p className="muted">当前摘要：{member.previousETag}<br />目标摘要：{member.etag}</p></details></td>
  </tr>)}</tbody></table></div>
}

export function SchemaFamilyPublicationPanel({ api, record, pending, disabled, dirty, supportedChanges = [], onPending, onBusy, onCompleted }: {
  api: ApiClient; record: DefinitionRecord; pending?: FamilyPending; disabled: boolean; dirty: boolean; supportedChanges?: string[];
  onPending: (value?: FamilyPending) => void; onBusy: (value: boolean) => void; onCompleted: () => Promise<void>
}) {
  const [open, setOpen] = useState(false)
  const [preview, setPreview] = useState<SchemaFamilyPreview>()
  const [previewDraftETag, setPreviewDraftETag] = useState('')
  const [confirmed, setConfirmed] = useState(false)
  const [removalConfirmed, setRemovalConfirmed] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [accessDenied, setAccessDenied] = useState(!!pending?.publication && pending.publication.members.length === 0)
  const [operationId, setOperationId] = useState('')
  const [planInput, setPlanInput] = useState('')
  const publication = pending?.publication
  const working = familyInProgress(pending)
  const metadataSupported = supportedChanges.includes('metadata-v1')
  const alterationSupported = supportedChanges.includes('alteration-v1')
  const retirementSupported = supportedChanges.includes('retirement-v1')
  const removalSupported = supportedChanges.includes('removal-v1')
  const copySupported = supportedChanges.includes('copy-v1')
  const abstractSupported = supportedChanges.includes('abstract-v1')
  const reparentSupported = supportedChanges.includes('reparent-v1')
  const supportedDescription = ['安全追加', ...(metadataSupported ? ['统一更新字段、索引展示名与已有虚拟公式输入'] : []), ...(alterationSupported ? ['无损扩型与索引字段切换'] : []), ...(retirementSupported ? ['退役普通字段'] : []), ...(removalSupported ? ['移除已退役普通列'] : []), ...(copySupported ? ['逐模型复制到新增字段'] : []), ...(abstractSupported ? ['转换根模型的抽象性质'] : []), ...(reparentSupported ? ['更换父模型并保留旧字段'] : [])].join('，或')
  const changeKind = publication?.changeKind ?? pending?.changeKind ?? preview?.changeKind
  const perform = async (work: () => Promise<void>) => { setBusy(true); onBusy(true); setError(''); try { await work() } catch (cause) { if (cause instanceof ApiError && [401, 403, 404].includes(cause.status)) setAccessDenied(true); setError(cause instanceof Error ? cause.message : '操作失败，请核对原发布状态。') } finally { setBusy(false); onBusy(false) } }
  function checkPublication(value: SchemaFamilyPublication, redacted = false) {
    if (!value || !value.id || !value.planETag || value.rootId !== record.definition.id || value.tenantId !== record.definition.tenantId || !value.status) throw new Error('继承族操作身份不匹配，请核对原发布状态。')
    if (!['preparing', 'prepare_failed', 'committed', 'activation_pending', 'succeeded', 'rejected'].includes(value.status)) throw new Error('发布状态未知，请核对原操作。')
    checkChangeKind(value.changeKind)
    if (!redacted) { checkMembers(value.members, value.rootId); checkAncestors(value.ancestors, value.changeKind) }
    return value
  }
  async function accept(value: SchemaFamilyPublication, original: FamilyPending, redacted = false) {
    checkPublication(value, redacted)
    if (original.publication && original.publication.id !== value.id) throw new Error('返回的操作 ID 与原操作不一致。')
    if (value.planETag !== original.planETag) throw new Error('继承族计划凭证不匹配，请核对原发布状态。')
    if ((value.changeKind ?? '') !== (original.changeKind ?? '')) throw new Error('继承族更新类型与原计划不匹配，请核对原发布状态。')
    setAccessDenied(redacted)
    onPending({ ...original, publication: redacted ? { ...value, members: [], ancestors: undefined, error: undefined } : value })
    if (!redacted && value.status === 'succeeded') {
      setOpen(false); setPreview(undefined); setConfirmed(false); setRemovalConfirmed(false)
      await onCompleted()
    }
  }
  async function acceptFailure(cause: unknown, original?: FamilyPending) {
    if (cause instanceof SchemaFamilyApiError && cause.familyPublication) {
      await accept(cause.familyPublication, original ?? { draftETag: record.etag, planETag: cause.familyPublication.planETag, changeKind: cause.familyPublication.changeKind }, [401, 403].includes(cause.status))
    }
  }
  function showPreview() {
    onPending(undefined)
    setOpen(true); setPreview(undefined); setConfirmed(false); setRemovalConfirmed(false)
    void perform(async () => {
      const value = await api.previewSchemaFamily(record.definition.id, record.etag)
      if (value.rootId !== record.definition.id || !value.etag) throw new Error('继承族计划身份不匹配，请重新预览。')
      checkChangeKind(value.changeKind)
      checkMembers(value.members, value.rootId)
      checkAncestors(value.ancestors, value.changeKind)
      setAccessDenied(false)
      setPreviewDraftETag(record.etag)
      setPreview(value)
    })
  }
  function publish() {
    if (!preview || !confirmed || preview.changeKind === 'removal-v1' && !removalConfirmed || dirty || busy || previewDraftETag !== record.etag) return
    const intent: FamilyPending = { draftETag: record.etag, planETag: preview.etag, changeKind: preview.changeKind }
    onPending(intent)
    void perform(async () => {
      try { await accept(await api.publishSchemaFamily(record.definition.id, intent.draftETag, intent.planETag), intent) }
      catch (cause) {
        if (cause instanceof SchemaFamilyApiError && cause.familyPublication) await acceptFailure(cause, intent)
        else if (cause instanceof ApiError && [400, 409, 412, 422, 428].includes(cause.status) && beforeRegistration.has(cause.code)) {
          onPending(undefined); setPreview(undefined); setConfirmed(false); setRemovalConfirmed(false)
        }
        throw cause
      }
    })
  }
  function resume() {
    if (!pending || busy || !publication?.id || !working) return
    const intent = pending
    void perform(async () => {
      try { await accept(await api.resumeSchemaFamilyPublication(publication.id, intent.planETag), intent) }
      catch (cause) { await acceptFailure(cause, intent); throw cause }
    })
  }
  function openLookup() {
    if (!working) {
      onPending(undefined)
      setPreview(undefined)
      setConfirmed(false)
      setRemovalConfirmed(false)
    }
    setOpen(true)
  }
  function lookup(plan: string) {
    if (!plan || busy || (working && plan !== pending?.planETag)) return
    openLookup()
    void perform(async () => {
      let value: SchemaFamilyPublication
      try {
        value = await api.lookupSchemaFamilyPublication(record.definition.id, plan)
      } catch (cause) {
        if (cause instanceof ApiError && cause.status === 409) throw new Error('此计划匹配多条发布记录，请按操作 ID 核对。')
        if (cause instanceof ApiError && cause.status === 404) throw new Error('未找到原操作。请核对模型和计划摘要，暂勿重新发布。')
        throw cause
      }
      checkPublication(value)
      if (value.planETag !== plan) {
        throw new Error('发布记录与原计划不一致，请重新核对。')
      }
      if (working && preview && (value.members.length !== preview.members.length || preview.members.some(member =>
        !value.members.some(row => row.definitionId === member.definitionId && row.etag === member.etag && row.previousETag === member.previousETag)))) {
        throw new Error('发布成员与预览不一致，请核对原操作。')
      }
      await accept(value, working && pending ? pending : { draftETag: record.etag, planETag: plan, changeKind: value.changeKind })
    })
  }
  function read(id = publication?.id || operationId.trim()) {
    if (!id || busy) return
    openLookup()
    void perform(async () => {
      try {
        const value = checkPublication(await api.getSchemaFamilyPublication(id))
        if (value.id !== id) throw new Error('返回的操作 ID 与查询不一致。')
        await accept(value, working && pending ? pending : { draftETag: record.etag, planETag: value.planETag, changeKind: value.changeKind })
      } catch (cause) { await acceptFailure(cause, working ? pending : undefined); throw cause }
    })
  }
  return <section className="model-preview schema-family-publication" aria-label="继承族发布">
    <div className="model-section-heading"><div><h3>继承族更新</h3><p className="muted">核对本模型及完整后代范围；全部模型准备完成后统一生效。</p></div>
      <button type="button" className="button" disabled={disabled && !working || busy || dirty && !working} onClick={() => working || publication?.status === 'succeeded' ? setOpen(true) : showPreview()}>{working ? <RefreshCw size={16} /> : <FileCode2 size={16} />}{working ? '查看并恢复继承族发布' : publication?.status === 'succeeded' ? '查看继承族状态' : '预览继承族计划'}</button></div>
    {dirty && <p className="muted">请先保存当前草稿，再预览完整继承族。</p>}
    {!dirty && record.status !== 'draft' && !working && <p className="muted">{alterationSupported || retirementSupported || removalSupported || copySupported || abstractSupported || reparentSupported ? '完成支持范围内的单类修改并保存草稿后，可预览继承族计划。' : metadataSupported ? '追加属性或索引，或调整本地展示名、虚拟公式输入并保存草稿后，可预览继承族计划。' : '追加属性或索引并保存草稿后，可预览继承族计划。'}</p>}
    {working && <p className="notice" role="status">{stage(publication?.status)}。编辑已暂停，{publication ? '请继续原计划' : '请先查找原操作'}；关闭窗口不会取消服务端操作。{publication?.id && <code>{publication.id}</code>}</p>}
    <details><summary>读取已有继承族操作</summary>
      <div className="schema-family-lookup"><label>操作 ID<input className="field" value={operationId} onChange={event => setOperationId(event.target.value)} /></label><button type="button" className="button" disabled={busy || !operationId.trim() || dirty} onClick={() => read(operationId.trim())}>读取操作状态</button></div>
      {!working && <div className="schema-family-lookup"><label>计划摘要<input className="field" placeholder="没有操作 ID 时，输入 64 位计划摘要" value={planInput} onChange={event => setPlanInput(event.target.value)} /></label><button type="button" className="button" disabled={busy || dirty || !/^[a-f0-9]{64}$/.test(planInput.trim())} onClick={() => lookup(planInput.trim())}>按摘要查找</button></div>}
    </details>
    {open && <Dialog wide title="继承族发布" onClose={() => setOpen(false)} closeDisabled={busy}>
      <p className="muted">发布会短暂停止整个继承族的读写。{metadataSupported || alterationSupported || retirementSupported || removalSupported || copySupported || abstractSupported || reparentSupported ? `支持${supportedDescription}；` : '仅支持追加安全字段或索引；'}完整范围由服务端重新授权和核对，不受当前分类筛选限制。</p>
      {changeKind === 'reparent-v1' && <p className="notice" role="status"><strong>更换父模型，保留全部旧字段和来源</strong><br />旧父独有字段、索引及永久删除标记将只读保留，不删除旧列、不按同名接管。新父新增字段按预览填入默认值或空值；记录并发凭证可能更新，保存前请重新读取。新旧祖先在整个计划完成前不能进行结构迁移，中断后继续原计划。</p>}
      {changeKind === 'abstract-v1' && <p className="notice" role="status"><strong>仅转换根模型的抽象性质</strong><br />后代保留各自设置，已有字段、物理表和记录并发凭证保持。转换为抽象模型须无直接实例、未处理导入及未结束记录计算；不会自动删除或移动记录。整个族统一暂停和恢复，不可绕过原计划单独放行。</p>}
      {changeKind === 'copy-v1' && <p className="notice" role="status"><strong>逐模型复制一次，保留来源字段</strong><br />每个模型只复制自身记录中的来源值到新增字段，后代不继承持续复制规则。来源字段需逐模型具备全记录读取权限。记录并发凭证会更新，保存前请重新读取；中断后继续原计划，已完成的复制不会重复执行。</p>}
      {changeKind === 'metadata-v1' && <p className="notice" role="status"><strong>仅更新定义，不修改表结构或业务记录</strong><br />展示名与同记录虚拟公式输入将统一生效；实例 ID 和并发凭证保持，已有查询分页需重新运行。整个族仍会短暂停止读写。</p>}
      {changeKind === 'alteration-v1' && <p className="notice" role="status"><strong>无损扩型与索引字段切换</strong><br />支持范围内的字段扩型会更新已有记录的并发凭证，保存修改前请重新读取记录；仅切换索引字段时不轮换记录凭证。实例 ID 保持，已有查询分页需重新运行。整个族仍会短暂停止读写。</p>}
      {changeKind === 'retirement-v1' && <p className="notice" role="status"><strong>先退役，保留已有值</strong><br />本次仅标记普通字段退役，不移除列或已有值，记录并发凭证保持。只有上一当前定义中已退役的字段，才可另存草稿申请移除；不能在同一份计划中退役并删除。整个族仍会短暂停止读写。</p>}
      {changeKind === 'removal-v1' && <p className="notice notice-error" role="status"><strong>永久移除已退役普通列</strong><br />将从全部受影响模型永久移除业务列及其中的值，不能撤回。不会清除变更历史或备份中的既有内容；删除标识将永久保留，不能复用。记录并发凭证会更新，保存前请重新读取；失败后只能继续原计划。</p>}
      {error && <p className="notice notice-error" role="alert">{error}</p>}
      {preview && previewDraftETag !== record.etag && <p className="notice" role="status">草稿已经变化，请关闭后重新预览完整继承族。</p>}
      {busy && <p className="muted" role="status"><LoaderCircle className="model-spin" size={16} />正在核对继承族操作…</p>}
      {working && !publication && <div className="notice" role="status"><strong>尚未收到发布回执</strong><p>请先查找原操作。查找只读取状态，不会再次发布。</p></div>}
      {publication && <div className="notice family-status" role="status"><strong>{stage(publication.status)}</strong>{publication.status !== 'rejected' && <FamilyProgress status={publication.status} />}<p>操作 ID：<code>{publication.id}</code></p>{!accessDenied && publication.error && <p>{publication.error}</p>}</div>}
      {(pending || preview) && !accessDenied && <details className="family-digest"><summary>计划摘要</summary><code>{pending?.planETag ?? preview?.etag}</code></details>}
      {(working || publication) && <p className="muted">恢复会使用原操作及原计划，不会重新创建迁移，也不会只放行准备完成的模型。</p>}
      {!accessDenied && (publication?.members || preview?.members) && <><p>完整影响范围：{(publication?.members || preview!.members).length} 个模型</p><MemberPlans published={!!publication} members={publication?.members || preview!.members} /></>}
      {!accessDenied && !!(publication?.ancestors || preview?.ancestors)?.length && <details><summary>核对新旧祖先与固定摘要</summary><div className="table-wrap"><table aria-label="换父祖先上下文"><thead><tr><th>祖先模型</th><th>参与范围</th><th>固定摘要</th></tr></thead><tbody>{(publication?.ancestors || preview?.ancestors)?.map(item => <tr key={item.definitionId}><td>{item.name}<small className="muted">{item.definitionId}</small></td><td>{item.role === 'old-ancestor' ? '原父链' : item.role === 'new-ancestor' ? '新父链' : '共同祖先'}</td><td><code>{item.etag}</code></td></tr>)}</tbody></table></div></details>}
      {!working && !publication && preview && <><label className="schema-family-confirm"><input type="checkbox" checked={confirmed} onChange={event => setConfirmed(event.target.checked)} />我已核对完整影响范围，确认统一发布以上模型</label>
        {changeKind === 'removal-v1' && <label className="schema-family-confirm"><input type="checkbox" checked={removalConfirmed} onChange={event => setRemovalConfirmed(event.target.checked)} />我确认永久移除全部受影响模型中的这些列和值，并理解此操作不能撤回</label>}</>}
      <div className="model-inline-actions schema-family-actions"><button type="button" className="button" disabled={busy} onClick={() => setOpen(false)}>关闭</button>
        {publication?.id && <button type="button" className="button" disabled={busy} onClick={() => read()}>刷新状态</button>}
        {working && pending && !publication ? <button type="button" className="button primary" disabled={busy} onClick={() => lookup(pending.planETag)}><Search size={16} />查找原操作</button>
          : working ? <button type="button" className="button primary" disabled={busy} onClick={resume}><RefreshCw size={16} />继续原计划</button>
          : !publication && preview && <button type="button" className={`button ${changeKind === 'removal-v1' ? 'danger' : 'primary'}`} disabled={busy || !confirmed || changeKind === 'removal-v1' && !removalConfirmed || dirty || disabled || previewDraftETag !== record.etag} onClick={publish}><Send size={16} />{changeKind === 'removal-v1' ? '确认移除整个继承族的列' : '确认发布整个继承族'}</button>}
      </div>
    </Dialog>}
  </section>
}
