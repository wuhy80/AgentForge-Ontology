import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { ApiClient } from '../../lib/api'
import type { LinkNeighborhood } from '../../lib/types'
import { LinkNeighborhoodPreview } from './LinkNeighborhoodPreview'

const anchor = '11111111-1111-4111-8111-111111111111'
const target = '22222222-2222-4222-8222-222222222222'
const start = { id: anchor, depth: 0 }
const empty = { nodes: [start], edges: [], truncated: false }

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

function setup(response: LinkNeighborhood) {
  vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null)
  const linkNeighborhood = vi.fn().mockResolvedValue(response)
  render(<LinkNeighborhoodPreview api={{ linkNeighborhood } as unknown as ApiClient} linkId="hierarchy"
    instanceId={anchor} direction="in" hierarchies={[]} contextId="collection" />)
  return {
    linkNeighborhood,
    setTarget: (value: string) => fireEvent.change(screen.getByLabelText('目标记录 ID'), { target: { value } }),
    run: () => fireEvent.click(screen.getByRole('button')),
  }
}

it('普通邻域按可见最短距离统计关联，截断时注明范围，改变目标后清除旧结果', async () => {
  const { run, setTarget, linkNeighborhood } = setup({
    ...empty, nodes: [start, { id: 'a', depth: 1 }, { id: 'b', depth: 1 }, { id: 'c', depth: 2 }], truncated: true,
  })
  run()
  await screen.findByText(/直接关联 2 条/)
  const status = screen.getByRole('status')
  expect(status.textContent).toContain('直接关联 2 条 · 间接关联 1 条')
  expect(status.textContent).toContain('第 1 层 2 条 · 第 2 层 1 条')
  expect(status.textContent).toContain('统计不完整')
  setTarget('bad')
  expect(screen.queryByRole('status')).toBeNull()
  expect((screen.getByRole('button') as HTMLButtonElement).disabled).toBe(true)
  expect(linkNeighborhood).toHaveBeenCalledTimes(1)
})

it('向祖先查找时保留上下文和边的实际方向，路径不作为完整影响范围展示', async () => {
  const { setTarget, run, linkNeighborhood } = setup({
    pathStatus: 'found', truncated: false, nodes: [start, { id: target, depth: 1 }],
    edges: [{ sourceId: target, targetId: anchor }],
  })
  setTarget(' ' + target + ' ')
  run()
  expect(await screen.findByText(/最短路径 1 跳/)).toBeTruthy()
  expect(linkNeighborhood).toHaveBeenCalledWith('hierarchy', anchor, 'in', 3, expect.any(AbortSignal), [], 'collection', target)
  expect(screen.queryByText(/直接关联/)).toBeNull()
  fireEvent.click(screen.getByText('查看记录标识和关系'))
  expect(screen.getByText('终点 → 起点')).toBeTruthy()
  fireEvent.change(screen.getByRole('combobox'), { target: { value: '4' } })
  expect(screen.queryByRole('status')).toBeNull()
})

it.each([
  ['found', '起点与终点相同'],
  ['unreachable', '没有到达目标的可见路径'],
  ['depth_limit', '已达到 3 层上限'],
] as const)('区分单节点路径状态 %s', async (pathStatus, message) => {
  const { setTarget, run } = setup({ ...empty, pathStatus })
  setTarget(pathStatus === 'found' ? anchor : target)
  run()
  expect(await screen.findByText(new RegExp(message))).toBeTruthy()
  expect(screen.queryByText('查看记录标识和关系')).toBeNull()
})

it('旧服务仅返回邻域时明确拒绝将其展示为路径', async () => {
  const { setTarget, run } = setup(empty)
  setTarget(target)
  run()
  expect((await screen.findByRole('alert')).textContent).toContain('未返回最短路径状态')
})

it('目标只按需传入，保留原方向、合并关系和上下文参数', async () => {
  const fetch = vi.fn().mockImplementation(async () => Response.json(empty))
  vi.stubGlobal('fetch', fetch)
  const api = new ApiClient()
  await api.linkNeighborhood('hierarchy', anchor, 'in', 3)
  await api.linkNeighborhood('hierarchy', anchor, 'out', 5, undefined, ['first', 'second'], 'scope', target)
  const params = fetch.mock.calls.map(([path]) => new URL(path, 'https://example.org').searchParams)
  expect(params[0].has('targetInstanceId')).toBe(false)
  expect(params[1].getAll('additionalLinkId')).toEqual(['first', 'second'])
  expect(params[1].get('direction')).toBe('out')
  expect(params[1].get('contextId')).toBe('scope')
  expect(params[1].get('targetInstanceId')).toBe(target)
})
