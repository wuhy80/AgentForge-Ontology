import { expect, test } from '@playwright/test'
import type { QuerySpec } from '../src/lib/types'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) for (const same of [false, true]) {
  test(`组合归属实例图 ${same ? '同模型' : '跨模型'} ${theme} ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    const state = await ontologyFixture(page)
    const linkId = same ? 'note-reference' : 'note-tags'
    const target = same ? 'notes' : 'tags'
    const definition = state.current.find(item => item.definition.id === linkId)!.definition
    definition.name = '笔记组合'
    definition.link = {
      sourceSchemaId: 'notes', targetSchemaId: target, forwardName: '包含', reverseName: '属于',
      composition: true, cardinality: '1:N', onDelete: 'restrict', storageBinding: { mode: 'managed' },
    }
    const queries: QuerySpec[] = []
    let denied = false
    const partTitle = '第一节' + '长标题'.repeat(30)
    await page.route('**/api/data/query', async route => {
      const spec = route.request().postDataJSON() as QuerySpec
      queries.push(spec)
      if (denied) return route.fulfill({ status: 403, json: { error: { code: 'forbidden', message: '关系访问权限已撤销' } } })
      const schemaId = spec.from.schemaId!
      const fields = state.current.find(item => item.definition.id === schemaId)!.definition.schema!.properties
      const row = (id: string, title: string) => ({ id, schemaId, etag: 'fixture-row', values: { [schemaId + '-title']: title } })
      const owner = row('owner-private', '装订手册')
      const part = row('part-private', partTitle)
      if (!spec.via) {
        const data = same ? [owner, part] : schemaId === 'notes' ? [owner] : [part]
        return route.fulfill({ json: { fields, data, hasMore: false } })
      }
      if (spec.via.direction === 'in') return route.fulfill({ json: { fields, data: [owner], hasMore: false } })
      if (spec.page.cursor) return route.fulfill({ json: { fields, data: [row('sixth-private', '附录')], hasMore: false } })
      const data = [part, ...[2, 3, 4, 5].map(index => row('part-private-' + index, '章节 ' + index))]
      return route.fulfill({ json: { fields, data, hasMore: true, nextCursor: 'next-parts' } })
    })
    await page.goto('/#models/' + linkId)
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    const editor = page.getByRole('region', { name: '模型编辑', exact: true })
    await editor.getByRole('tab', { name: '数据预览', exact: true }).click()
    const graph = editor.getByRole('figure', { name: '组合归属实例图' })
    const read = editor.getByRole('button', { name: '读取起点记录' })
    const start = editor.getByRole('combobox', { name: /^起点记录/ })
    const run = editor.getByRole('button', { name: '查询关联记录' })
    await expect(run).toBeDisabled()
    expect(queries).toHaveLength(0)
    await read.click()
    await start.selectOption('owner-private')
    await run.scrollIntoViewIfNeeded()
    await run.focus()
    await expect(run).toBeFocused()
    await run.press('Enter')
    await expect(graph).toContainText('整体 · 笔记 · 已选')
    await expect(graph).toContainText('第一节')
    await expect(graph).toContainText('第 5 行')
    await expect(graph).not.toContainText(/private|next-parts/)
    expect(queries).toHaveLength(2)
    expect(queries[1]).toMatchObject({ from: { schemaId: target }, via: { linkId, direction: 'out', instanceId: 'owner-private' }, page: { limit: 5 } })
    await graph.scrollIntoViewIfNeeded()
    await expect(graph).toBeInViewport()
    if (!same) await graph.screenshot({ path: `.cache/composition-${width}-${theme}.png` })
    expect(await graph.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    const next = editor.getByRole('button', { name: '关联下一页' })
    await next.scrollIntoViewIfNeeded()
    await expect(next).toBeInViewport()
    await next.click()
    await expect(graph).toContainText('第 2 页')
    await expect(graph).toContainText('附录')
    await expect(graph).not.toContainText('第一节')
    await expect(next).toBeDisabled()
    expect(queries[2]).toEqual({ ...queries[1], page: { limit: 5, cursor: 'next-parts' } })
    await editor.getByRole('combobox', { name: /^查询方向/ }).selectOption('in')
    await expect(graph).toHaveCount(0)
    await expect(start).toHaveCount(0)
    await read.click()
    await start.selectOption('part-private')
    await run.click()
    await expect(graph).toContainText(/整体 · 笔记 · 第 1 行.*装订手册.*直接部件.*已选.*第一节/)
    expect(queries[4]).toMatchObject({ from: { schemaId: 'notes' }, via: { linkId, direction: 'in', instanceId: 'part-private' } })
    denied = true
    await run.click()
    await expect(editor.getByRole('alert')).toContainText('关系访问权限已撤销')
    await expect(graph).toHaveCount(0)
    await expect(start).toHaveCount(0)
    await expect(editor.getByRole('table', { name: '关系数据预览' })).toHaveCount(0)
    expect(queries).toHaveLength(6)
    expect(state.businessRequests).toEqual([])
    expect(state.errors).toEqual([])
  })
}
