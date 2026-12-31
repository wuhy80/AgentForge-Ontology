import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`多模型建议逐项填入，保留依赖检查 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  fixture.administrator = true
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { schemaSuggestions: true, schemaBundleSuggestions: true } }))
  const sent: unknown[] = []
  await page.route('**/api/metadata/schema-suggestions', route => {
    expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
    sent.push(route.request().postDataJSON())
    return route.fulfill({ json: {
      enums: [{ name: '审核状态', items: [{ code: 'pending', label: '待审核' }, { code: 'approved', label: '已通过' }] }],
      schemas: [
        { name: '审核记录', properties: [{ name: '状态', dataType: 'string', required: true, enumName: '审核状态' }] },
        { name: '笔记', properties: [{ name: '标题', dataType: 'text', required: true }] },
        { name: '标签', properties: [{ name: '标签名称', dataType: 'text', required: true }] },
      ],
      links: [
        { name: '标签归类笔记', sourceName: '标签', targetName: '笔记', cardinality: '1:N' },
        { name: '审核记录指向笔记', sourceName: '审核记录', targetName: '笔记', cardinality: 'N:1' },
      ],
    } })
  })
  await page.setViewportSize({ width, height: width === 390 ? 760 : 1000 })
  await page.goto('/#models')
  await page.getByRole('button', { name: theme, exact: true }).click()
  const editor = page.getByRole('region', { name: '模型编辑', exact: true })
  const dialog = page.getByRole('dialog', { name: 'AI 辅助建模' })
  const start = async () => {
    await page.getByRole('button', { name: '新建定义', exact: true }).click()
    await editor.getByRole('button', { name: 'AI 辅助建模' }).click()
  }
  const back = async () => {
    await editor.getByRole('button', { name: '返回模型列表' }).click()
    await editor.getByRole('button', { name: '放弃修改并返回' }).click()
  }
  const fill = (name: string) => dialog.getByRole('button', { name: '填入' + name, exact: true })
  await start()
  await dialog.getByLabel('建议范围').selectOption({ label: '多模型' })
  await dialog.getByLabel('业务需求').fill('笔记审核与归类')
  await dialog.getByRole('button', { name: '生成建议' }).click()
  await expect(dialog.getByRole('heading', { name: /多模型建议/ })).toBeFocused()
  await expect(fill('笔记')).toBeDisabled()
  await expect(fill('审核记录')).toBeDisabled()
  await expect(fill('审核记录指向笔记')).toBeDisabled()
  await fill('标签归类笔记').scrollIntoViewIfNeeded()
  await expect(fill('标签归类笔记')).toBeInViewport()
  expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
  await fill('审核状态').press('Enter')
  await expect(editor.getByLabel('枚举值1编码')).toHaveValue('pending')
  await expect(editor.getByLabel('枚举值2标签')).toHaveValue('已通过')
  await back()
  await start()
  await fill('标签归类笔记').click()
  await expect(editor.getByRole('combobox', { name: '来源模型', exact: true })).toHaveValue('tags')
  await expect(editor.getByRole('combobox', { name: '目标模型', exact: true })).toHaveValue('notes')
  await expect(editor.getByRole('combobox', { name: '关系基数', exact: true })).toHaveValue('1:N')
  await back()
  await start()
  await dialog.getByRole('button', { name: '清除方案' }).click()
  await expect(fill('审核状态')).toHaveCount(0)
  expect(sent).toEqual([{ prompt: '笔记审核与归类', scope: 'bundle' }])
  expect(fixture.businessRequests).toEqual([])
  expect(fixture.errors).toEqual([])
})
