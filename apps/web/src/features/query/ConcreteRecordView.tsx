import { useEffect, useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { DefinitionRecord } from '../../lib/types'
import { Dialog } from '../../components/Dialog'
import { InstanceDialog } from './InstanceDialog'
import { RelatedInstances } from './RelatedInstances'
import { errorMessage } from './query'

// Subtype results retain their concrete identity. Never route writes through
// the root model merely because that model was selected in the query editor.
export function ConcreteRecordView({ api, schemaId, instanceId, schemas, root, related, onClose, onChanged, onForbidden }: {
  api: ApiClient; schemaId: string; instanceId: string; schemas: DefinitionRecord[]; root: DefinitionRecord; related?: boolean;
  onClose: () => void; onChanged: (message: string) => void; onForbidden: (message: string) => void
}) {
  const known = schemaId === root.definition.id ? root : schemas.find(item => item.definition.id === schemaId)
  const [resolved, setResolved] = useState<DefinitionRecord>()
  const [error, setError] = useState('')
  useEffect(() => {
    setResolved(undefined); setError('')
    if (known) return
    const controller = new AbortController()
    // Business discovery does not require definition-author privileges.
    api.queryContext({ schemaId, limit: 1 }, controller.signal).then(context => {
      if (controller.signal.aborted) return
      const model = context.models.find(item => item.schemaId === schemaId)
      if (!model) throw new Error('此具体模型当前不可查询，请重新核对授权。')
      setResolved({ status: 'active', etag: '', definition: { id: schemaId, tenantId: root.definition.tenantId, categoryId: model.categoryId, groupId: '', kind: 'schema', name: model.name,
        schema: { mode: 'schema_2_db', storageLayout: 'single', properties: model.fields } } })
    }).catch(cause => { if (!controller.signal.aborted) setError(errorMessage(cause)) })
    return () => controller.abort()
  }, [api, schemaId, known, root.definition.tenantId])
  const current = known ?? resolved
  if (!current) return <Dialog title="读取记录模型" onClose={onClose}><p className={error ? 'notice notice-error' : 'muted'} role={error ? 'alert' : 'status'}>{error || '正在读取当前授权的具体模型…'}</p></Dialog>
  return related ? <RelatedInstances api={api} schema={current} instanceId={instanceId} onClose={onClose} onForbidden={onForbidden} />
    : <InstanceDialog api={api} schema={current} instanceId={instanceId} onClose={onClose} onChanged={onChanged} onForbidden={onForbidden} />
}
