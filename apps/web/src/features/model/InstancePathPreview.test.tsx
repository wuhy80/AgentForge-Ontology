import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { ApiClient } from '../../lib/api'
import type { SchemaLink } from '../../lib/types'
import { InstancePathPreview } from './InstancePathPreview'

const id = '11111111-1111-4111-8111-111111111111'
const target = '22222222-2222-4222-8222-222222222222'
const reverse: SchemaLink = {
  linkRef: { id: 'l' }, sourceSchemaId: 'a', targetSchemaId: 'b', direction: 'in',
  cardinality: 'N:1', name: '属于', hasStorageBinding: true, storageMode: 'managed',
}
afterEach(() => { cleanup(); vi.unstubAllGlobals() })

function setup(links = [reverse]) {
  const api = {
    schemaLinks: vi.fn().mockResolvedValue([]),
    getCurrent: vi.fn().mockResolvedValue({ status: 'active', definition: { id: 'b', name: '项目', schema: {} } }),
    instancePath: vi.fn(),
  }
  render(<InstancePathPreview api={api as unknown as ApiClient} schemaId="a" schemaName="任务" instanceId={id} links={links} />)
  return api
}

it('剔除未绑定、外部映射、时态和上下文关系', () => {
  setup([{ ...reverse, hasStorageBinding: false }, { ...reverse, storageMode: 'junction' },
    { ...reverse, temporal: true }, { ...reverse, contextSchemaId: 'ctx' }])
  expect(screen.queryByText('跨模型最短路径')).toBeNull()
})

async function selectTarget() {
  fireEvent.click(screen.getByText('跨模型最短路径'))
  fireEvent.change(await screen.findByLabelText('加入关系'), { target: { value: 'l' } })
  fireEvent.change(await screen.findByLabelText('目标记录 ID'), { target: { value: target } })
  fireEvent.click(screen.getByRole('button', { name: '查找最短路径' }))
}

it('按反向遍历展示真实边，切换方向后清除旧路径和选择', async () => {
  const api = setup()
  expect(api.schemaLinks).not.toHaveBeenCalled()
  api.instancePath.mockResolvedValue({
    pathStatus: 'found', truncated: false,
    nodes: [{ schemaId: 'a', id, depth: 0 }, { schemaId: 'b', id: target, depth: 1 }],
    edges: [{ sourceId: target, targetId: id, linkId: 'l' }],
  })
  await selectTarget()
  await screen.findByText('可见最短路径 1 跳')
  expect(screen.getByRole('list').textContent).toContain('属于 → 项目')
  expect(api.instancePath).toHaveBeenCalledWith('l', {
    schemaId: 'a', instanceId: id, direction: 'in', targetSchemaId: 'b', targetInstanceId: target, depth: 4, additionalLinkIds: [],
  }, expect.any(AbortSignal))
  fireEvent.change(screen.getByLabelText('遍历方向'), { target: { value: 'out' } })
  expect(screen.queryByRole('list')).toBeNull()
  expect(screen.queryByLabelText('目标模型')).toBeNull()
})

it('相同记录 ID 的错误模型不得作为目标展示', async () => {
  const api = setup()
  api.instancePath.mockResolvedValue({
    pathStatus: 'found', truncated: false,
    nodes: [{ schemaId: 'a', id, depth: 0 }, { schemaId: 'a', id: target, depth: 1 }],
    edges: [{ sourceId: target, targetId: id, linkId: 'l' }],
  })
  await selectTarget()
  expect((await screen.findByRole('alert')).textContent).toContain('路径结果与当前选择不符')
  expect(screen.queryByRole('list')).toBeNull()
})

it.each([['unreachable', '没有到达目标'], ['depth_limit', '已达到 4 层上限']])('区分 %s 与有效路径', async (pathStatus, message) => {
  const api = setup()
  api.instancePath.mockResolvedValue({ pathStatus, nodes: [{ schemaId: 'a', id, depth: 0 }], edges: [], truncated: false })
  await selectTarget()
  await screen.findByText(new RegExp(message))
  expect(screen.queryByRole('list')).toBeNull()
})

it('按重复参数传入另外三条关系，使用公开只读路径', async () => {
  const fetch = vi.fn().mockImplementation(async () => Response.json({}))
  vi.stubGlobal('fetch', fetch)
  const api = new ApiClient()
  await api.instancePath('first', {
    schemaId: 'a', instanceId: id, direction: 'out', targetSchemaId: 'b', targetInstanceId: target, depth: 8, additionalLinkIds: ['second', 'third', 'fourth'],
  })
  const url = new URL(fetch.mock.calls[0][0], 'https://example.org')
  expect(url.pathname).toBe('/api/data/links/first/instance-path')
  expect(url.searchParams.getAll('additionalLinkId')).toEqual(['second', 'third', 'fourth'])
  expect(url.searchParams.get('depth')).toBe('8')
})
