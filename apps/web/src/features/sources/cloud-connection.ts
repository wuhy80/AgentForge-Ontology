import type { DataSourceInput } from '../../lib/types'

export function cloudProvider(host: string) {
  const domain = host.trim().toLowerCase().replace(/\.$/, '')
  if (domain.endsWith('.neon.tech')) return 'Neon'
  if (domain.endsWith('.supabase.co') || domain.endsWith('.pooler.supabase.com')) return 'Supabase'
  if (domain.endsWith('.aivencloud.com')) return 'Aiven'
  if (domain.endsWith('.tidbcloud.com')) return 'TiDB Cloud'
  return ''
}

type Connection = Pick<DataSourceInput, 'driver' | 'host' | 'port' | 'database' | 'username' | 'password' | 'tlsMode' | 'channelBinding'>

// Parse the restricted direct-connection syntax locally. No URI or parser
// exception (which may contain credentials) crosses this boundary.
export function parseCloudConnection(text: string): Connection | { error: string } {
  const invalid = { error: '请粘贴包含用户名、密码、主机和库名的直连 URI，特殊字符需百分号编码。' }
  if (text.length > 16384) return invalid
  const uri = text.trim()
  if (/[\s\\#]|\p{Cc}/u.test(uri)) return invalid
  const parts = /^(postgres(?:ql)?|mysql):\/\/([^:@/?]+):([^@/?]+)@([a-z0-9.-]+)(?::(\d+))?\/([^/?]+)(?:\?(.*))?$/i.exec(uri)
  if (!parts) return invalid
  const driver = parts[1].toLowerCase() === 'mysql' ? 'mysql' : 'postgresql'
  const host = parts[4].toLowerCase()
  const port = Number(parts[5] ?? (driver === 'mysql' ? 3306 : 5432))
  if (!host.split('.').every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label)) || host.length > 253 || port < 1 || port > 65535) return invalid
  const issue = cloudEndpointIssue(host, port, driver)
  if (issue) return { error: issue }
  let channelBinding: Connection['channelBinding']
  const seen = new Set<string>()
  for (const part of parts[7]?.split('&') ?? []) {
    const [key, value, ...extra] = part.toLowerCase().split('=')
    if (!value || extra.length || seen.has(key)) return { error: '连接参数重复或格式无效，请核对直连 URI。' }
    seen.add(key)
    if (key === 'sslmode' && ['require', 'verify-ca', 'verify-full'].includes(value)) continue
    if (driver === 'postgresql' && key === 'channel_binding' && (value === 'require' || value === 'prefer')) {
      channelBinding = value
      continue
    }
    return { error: '仅支持严格加密的 sslmode 和 PostgreSQL 的 channel_binding=require 或 prefer。' }
  }
  try {
    const [username, password, database] = [parts[2], parts[3], parts[6]].map(decodeURIComponent)
    if ([username, password, database].some(value => /\p{Cc}/u.test(value)) || username.trim() !== username || database.trim() !== database || /[/\\?&#]/.test(database)) return invalid
    return { driver, host, port, database, username, password, tlsMode: 'verify-full', channelBinding }
  } catch {
    return invalid
  }
}

export function cloudEndpointIssue(input: string, port: number, driver: Connection['driver']) {
  const host = input.trim().toLowerCase().replace(/\.$/, '')
  const provider = cloudProvider(host)
  if (provider === 'TiDB Cloud') return 'TiDB Cloud 尚未完成独立产品适配，不能作为 MySQL 数据源连接。'
  if ((provider === 'Neon' && host.split('.')[0].endsWith('-pooler')) || host.endsWith('.pooler.supabase.com') || (provider === 'Supabase' && port === 6543)) {
    return '检测到连接池地址，请改用数据库直连 URI。'
  }
  if (provider === 'Supabase' && !/^db\.[^.]+\.supabase\.co$/.test(host)) return '请使用 Supabase 的 Direct connection 数据库地址，不要填写项目 API 地址。'
  if ((provider === 'Neon' || provider === 'Supabase') && driver !== 'postgresql') return '此云服务需要 PostgreSQL 驱动。'
  return ''
}
