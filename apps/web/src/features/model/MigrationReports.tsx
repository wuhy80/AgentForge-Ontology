import { useState } from 'react'
import { FileSearch } from 'lucide-react'
import { Dialog } from '../../components/Dialog'
import { MAX_MIGRATION_REPORT_BYTES, parseMigrationReport, type MigrationReport } from './migrationReport'

export function MigrationReports() {
  const [open, setOpen] = useState(false)
  return <>
    <button type="button" className="button" onClick={() => setOpen(true)}><FileSearch size={16} />迁移报告</button>
    {open && <ReportDialog onClose={() => setOpen(false)} />}
  </>
}

function ReportDialog({ onClose }: { onClose: () => void }) {
  const [preview, setPreview] = useState<Extract<MigrationReport, { previewOnly: true }>>()
  const [result, setResult] = useState<Extract<MigrationReport, { previewOnly: false }>>()
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const target = preview?.target
  const matches = preview && result && preview.sha256 === result.sha256 && preview.steps.length === result.completed

  async function read(file: File) {
    setError('')
    if (file.size > MAX_MIGRATION_REPORT_BYTES) {
      setError('文件超过 8 MiB，未载入。')
      return
    }
    setBusy(true)
    try {
      const report = parseMigrationReport(new TextDecoder('utf-8', { fatal: true }).decode(await file.arrayBuffer()))
      if (report.previewOnly) setPreview(report)
      else setResult(report)
    } catch {
      setError('未载入文件。请选择 ontology_migrate 输出的 UTF-8 JSON 预览或执行结果。')
    } finally {
      setBusy(false)
    }
  }

  return <Dialog wide title="迁移报告" description="只在浏览器内查看报告，关闭窗口后清空。不会上传文件或执行迁移。" onClose={onClose}>
    <div className="migration-report">
      <label>选择迁移报告
        <input className="field" type="file" aria-label="选择迁移报告" disabled={busy} accept=".json,application/json" onChange={event => {
          const file = event.currentTarget.files?.[0]
          event.currentTarget.value = ''
          if (file) void read(file)
        }} />
      </label>
      <div className="muted">逐个选择 ontology_migrate 输出的预览和执行结果 JSON（每份最多 8 MiB）。同类报告会替换，保留另一份供比对。</div>
      {busy && <div role="status">正在读取报告…</div>}
      {error && <div className="notice notice-error" role="alert">{error}{(preview || result) && ' 下方仍为上次载入的报告。'}</div>}
      {preview && result && (matches
        ? <div className="notice" role="status">两份报告的计划摘要和步骤数一致。</div>
        : <div className="notice notice-error" role="alert">计划摘要或步骤数不一致，请分别核对两份报告。</div>)}
      {result && <section>
        <h3>执行结果</h3>
        <strong>已完成 {result.completed} 步</strong>
        <p className="muted">仅显示文件记录，未向目标服务核实。</p>
        <details className="family-digest"><summary>结果中的计划摘要</summary><code>{result.sha256}</code></details>
      </section>}
      {preview && target && <section>
        <h3>迁移预览 · {preview.steps.length} 步</h3>
        <div>目标地址　{target.url}</div>
        <div>租户　{target.tenant}　分类　{target.category}</div>
        <div>新建定义分组　{target.groupName}（{target.groupId}）</div>
        <details className="family-digest"><summary>计划与来源文件摘要</summary>计划<code>{preview.sha256}</code>来源文件<code>{preview.sourceSha256}</code></details>
        {preview.steps.length === 0 ? <p>没有需要迁移的定义。</p> : <ol>
          {preview.steps.map((step, index) => <li key={index}>
            <strong>{step.name}</strong>　{step.action === 'create' ? '新建' : '追加'}{step.kind === 'schema' ? '模型' : step.kind === 'enum' ? '枚举' : '关系'}
            <div>{step.detail}</div>
            {step.storageEffect && <div className="muted">{step.storageEffect}</div>}
          </li>)}
        </ol>}
      </section>}
    </div>
  </Dialog>
}
