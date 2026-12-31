import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

test('未声明建模服务时可手工建模且隐藏 AI 入口', async ({ page }) => {
  const fixture = await ontologyFixture(page)
  fixture.administrator = true
  await page.goto('/#models')
  await page.getByRole('button', { name: '新建定义', exact: true }).click()
  const editor = page.getByRole('region', { name: '模型编辑', exact: true })
  await expect(editor.getByLabel('业务名称', { exact: true })).toBeEditable()
  await expect(editor.getByRole('button', { name: 'AI 辅助建模' })).toHaveCount(0)
})

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`AI 建模建议只填入未保存表单 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  fixture.administrator = true
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { schemaSuggestions: true } }))
  const sent: unknown[] = []
  const writes: string[] = []
  page.on('request', request => {
    if (request.method() !== 'GET' && request.url().includes('/api/metadata/definitions')) writes.push(request.url())
  })
  await page.route('**/api/metadata/schema-suggestions', route => {
    expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
    sent.push(route.request().postDataJSON())
    return route.fulfill({ json: { name: '图书', properties: [
      { name: '书名', dataType: 'string', required: true },
      { name: '是否归还', dataType: 'boolean', required: false },
      ...Array.from({ length: 10 }, (_, i) => ({ name: '记录' + (i + 1), dataType: 'text', required: false })),
    ] } })
  })
  await page.setViewportSize({ width, height: width === 390 ? 760 : 1000 })
  await page.goto('/#models')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('button', { name: '新建定义', exact: true }).click()
  const editor = page.getByRole('region', { name: '模型编辑', exact: true })
  const name = editor.getByLabel('业务名称', { exact: true })
  await name.fill('个人藏书')
  const launch = editor.getByRole('button', { name: 'AI 辅助建模' })
  await launch.click()
  const dialog = page.getByRole('dialog', { name: 'AI 辅助建模' })
  const prompt = dialog.getByLabel('业务需求')
  await expect(prompt).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(launch).toBeFocused()
  await launch.click()
  await prompt.fill('管理借阅')
  await dialog.getByRole('button', { name: '生成建议' }).click()
  await expect(dialog.getByRole('heading', { name: /填入预览.*个人藏书/ })).toBeFocused()
  await expect(editor.getByLabel('描述', { exact: true })).toHaveValue('')
  const confirm = dialog.getByRole('button', { name: '确认填入' })
  await confirm.scrollIntoViewIfNeeded()
  await expect(confirm).toBeInViewport()
  expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
  await page.screenshot({ path: `.cache/schema-suggestion-${width}-${theme}.png` })
  await confirm.click()
  await expect(launch).toBeFocused()
  await expect(name).toHaveValue('个人藏书')
  await expect(editor.getByLabel('描述', { exact: true })).toHaveValue('')
  await editor.getByRole('tab', { name: '属性配置' }).click()
  const table = editor.getByRole('table', { name: '对象属性列表' })
  await expect(table).toContainText('书名')
  await expect(table).toContainText('是否归还')
  expect(sent).toEqual([{ prompt: '管理借阅' }])
  expect(writes).toEqual([])
})
