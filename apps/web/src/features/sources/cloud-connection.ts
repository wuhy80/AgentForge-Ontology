import type { DataSourceInput } from '../../lib/types'

export function cloudProvider(host: string) {
  const domain = host.trim().toLowerCase().replace(/\.$/, '')
  if (domain.endsWith('.neon.tech')) return 'Neon'
  if (domain.endsWith('.supabase.co') || domain.endsWith('.pooler.supabase.com')) return 'Supabase'
  if (domain.endsWith('.aivencloud.com')) return 'Aiven'
  return ''
}

type Connection = Pick<DataSourceInput, 'driver' | 'host' | 'port' | 'database' | 'username' | 'password' | 'tlsMode'>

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
  const provider = cloudProvider(host)
  if ((provider === 'Neon' && host.split('.')[0].endsWith('-pooler')) || host.endsWith('.pooler.supabase.com') || (provider === 'Supabase' && port === 6543)) {
    return { error: '检测到连接池地址，请改用数据库直连 URI。' }
  }
  if ((provider === 'Neon' || provider === 'Supabase') && driver !== 'postgresql') return invalid
  if (parts[7] && !/^sslmode=(require|verify-ca|verify-full)$/i.test(parts[7])) {
    return { error: '无法应用连接参数。仅支持 sslmode=require、verify-ca 或 verify-full，统一校验证书与主机。' }
  }
  try {
    const [username, password, database] = [parts[2], parts[3], parts[6]].map(decodeURIComponent)
    if ([username, password, database].some(value => /\p{Cc}/u.test(value)) || username.trim() !== username || database.trim() !== database || /[/\\?&#]/.test(database)) return invalid
    return { driver, host, port, database, username, password, tlsMode: 'verify-full' }
  } catch {
    return invalid
  }
}
