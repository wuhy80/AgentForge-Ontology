import { describe, expect, it } from 'vitest'
import { cloudProvider, parseCloudConnection } from './cloud-connection'

describe('云端直连 URI', () => {
  it.each(['prefer', 'require'])('保留 PostgreSQL 通道绑定 %s', mode => {
    const query = '?channel_binding=' + mode + '&sslmode=require'
    expect(parseCloudConnection('postgres://u:p@ep-a.neon.tech/db' + query)).toMatchObject({ channelBinding: mode, tlsMode: 'verify-full' })
    expect(parseCloudConnection('mysql://u:p@example.org/db' + query)).toHaveProperty('error')
  })

  it.each([
    ['postgres', 'ep-a.neon.tech', 'Neon', 'postgresql', 5432],
    ['postgresql', 'db.example.supabase.co', 'Supabase', 'postgresql', 5432],
    ['mysql', 'example.aivencloud.com:12345', 'Aiven', 'mysql', 12345],
    ['mysql', 'example.org', '', 'mysql', 3306],
  ] as const)('解析 %s %s', (scheme, endpoint, provider, driver, port) => {
    const result = parseCloudConnection(scheme + '://a%40b:p%40ss%2F+%23@' + endpoint + '/%E5%BA%93?sslmode=require')
    expect(result).toEqual({ driver, host: endpoint.split(':')[0], port, database: '库', username: 'a@b', password: 'p@ss/+#', tlsMode: 'verify-full' })
    expect(cloudProvider(endpoint.split(':')[0])).toBe(provider)
  })

  it.each([
    'host/db?channel_binding=disable', 'host/db?channel_binding=require&channel_binding=prefer',
    'project.supabase.co/db', 'gateway.tidbcloud.com/db',
    'host/db?sslmode=disable', 'host/db?sslmode=require&sslmode=require', 'host/db?host=other',
    'host/db#extra', 'host/db%2Ftwo', 'host/%zz', 'host:65536/db', 'host:0/db', 'host@another/db',
    'ep-a-pooler.example.neon.tech/db', 'example.pooler.supabase.com:6543/db', 'db.example.supabase.co:6543/db',
  ])('拒绝 %s 且错误不回显密码', endpoint => {
    const result = parseCloudConnection('postgres://user:private@' + endpoint)
    expect(result).toHaveProperty('error')
    expect(JSON.stringify(result)).not.toContain('private')
  })
})
