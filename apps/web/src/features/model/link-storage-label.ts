import type { LinkStorageBinding, MappingSource } from '../../lib/types'

export function isSQLiteForeignKey(binding?: LinkStorageBinding) {
  return binding?.mode === 'foreign_key' && binding.dataSourceId?.startsWith('sqlite:') === true
}

export function sqliteForeignKeyLabel(label: string, source?: MappingSource) {
  if (!source) return label
  if (!source.sqliteWritable) return `${label}（只读）`
  return `${label}（来源${source.sqliteLinkWrites ? '已' : '未'}开启关系写入）`
}

export function linkStorageLabel(binding?: LinkStorageBinding, source?: MappingSource, suffix = '') {
  if (!binding) return '仅定义'
  if (binding.mode === 'managed') return `平台托管${suffix}`
  if (isSQLiteForeignKey(binding)) {
    return sqliteForeignKeyLabel(`SQLite 外键${suffix}`, source?.id === binding.dataSourceId ? source : undefined)
  }
  return `外部只读${suffix}`
}
