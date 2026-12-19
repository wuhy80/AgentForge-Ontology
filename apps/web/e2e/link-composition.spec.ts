import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Definition } from '../src/lib/types'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`组合归属 ${theme} ${width}px`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  await ontologyFixture(page)
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions', route => {
    if (route.request().method() !== 'POST') return route.fallback()
    saved = route.request().postDataJSON()
    return route.fulfill({ status: 201, json: {
      definition: { ...saved, id: 'new-composition', tenantId: 'ontology-explorer-fixture' }, status: 'draft', etag: 'saved',
    } })
  })
  await page.goto('/#models/new?kind=link')
  await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('textbox', { name: '业务名称', exact: true }).fill('笔记组合')
  await page.getByRole('combobox', { name: '分组', exact: true }).selectOption('content')
  await page.getByRole('combobox', { name: '来源模型', exact: true }).selectOption('notes')
  await page.getByRole('combobox', { name: '目标模型', exact: true }).selectOption('notes')
  await page.getByRole('textbox', { name: '正向业务名称' }).fill('包含段落')
  await page.getByRole('textbox', { name: '反向业务名称' }).fill('所属笔记')
  await page.getByRole('tab', { name: '数据映射' }).click()
  await page.getByRole('combobox', { name: '关系存储方式' }).selectOption('managed')
  const composition = page.getByRole('checkbox', { name: /组合归属/ })
  await composition.scrollIntoViewIfNeeded()
  await composition.focus()
  await expect(composition).toBeFocused()
  await composition.press('Space')
  await expect(composition).toBeChecked()
  const owner = page.getByRole('checkbox', { name: /强制归属/ })
  await expect(owner).not.toBeChecked()
  await composition.press('Tab')
  await expect(owner).toBeFocused()
  await owner.press('Space')
  await expect(owner).toBeChecked()
  await expect(composition).toBeDisabled()
  await owner.press('Space')
  await expect(composition).toBeEnabled()
  await expect(page.getByLabel('记录关系有效时间')).toBeDisabled()
  await expect(page.getByLabel('按来源对象维护成员顺序')).toBeDisabled()
  await expect(page.getByLabel('关系拓扑')).toBeDisabled()
  await expect(page.getByText(/所有组合关系共同检查循环/)).toBeVisible()
  await page.getByRole('tab', { name: '业务定义' }).click()
  for (const name of ['多对一', '多对多']) await expect(page.getByRole('option', { name })).toBeDisabled()
  await page.getByRole('tab', { name: '数据映射' }).click()
  await expect(composition).toBeChecked()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  const save = page.getByRole('button', { name: '保存草稿' })
  await save.scrollIntoViewIfNeeded()
  await expect(save).toBeInViewport()
  await save.click()
  await expect.poll(() => saved?.link).toMatchObject({ composition: true, sourceSchemaId: 'notes', targetSchemaId: 'notes',
    cardinality: '1:N', storageBinding: { mode: 'managed' } })
  expect(saved?.link).not.toHaveProperty('requiredOwner')
  expect(saved?.link).not.toHaveProperty('cascadeDeleteParts')
})

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) for (const mode of ['新建', '已有组合', '已强制']) {
  test(`强制归属 ${mode} ${theme} ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    const state = await ontologyFixture(page)
    const creating = mode === '新建'
    const active = state.current.find(item => item.definition.id === 'note-tags')!
    active.definition.link = { ...active.definition.link!, cardinality: '1:N', composition: true,
      requiredOwner: mode === '已强制' || undefined, cascadeDeleteParts: mode === '已强制' || undefined, storageBinding: { mode: 'managed' } }
    let saved: Definition | undefined
    await page.route(creating ? '**/api/metadata/definitions' : '**/api/metadata/definitions/note-tags/draft', route => {
      if (route.request().method() !== (creating ? 'POST' : 'PUT')) return route.fallback()
      saved = route.request().postDataJSON()
      const draft = { definition: { ...saved!, id: creating ? 'new-required' : 'note-tags', tenantId: active.definition.tenantId },
        status: 'draft' as const, hasCurrent: !creating, etag: 'saved-required' }
      state.drafts.push(draft)
      return route.fulfill({ status: creating ? 201 : 200, json: draft })
    })
    await page.goto(creating ? '/#models/new?kind=link' : '/#models/note-tags')
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    const editor = page.getByRole('region', { name: '模型编辑', exact: true })
    if (creating) {
      await editor.getByRole('textbox', { name: '业务名称', exact: true }).fill('笔记组合')
      await editor.getByRole('combobox', { name: '分组', exact: true }).selectOption('content')
      await editor.getByRole('combobox', { name: '来源模型', exact: true }).selectOption('notes')
      await editor.getByRole('combobox', { name: '目标模型', exact: true }).selectOption('tags')
      await editor.getByRole('textbox', { name: '正向业务名称' }).fill('包含标签')
      await editor.getByRole('textbox', { name: '反向业务名称' }).fill('所属笔记')
    } else {
      await expect(editor.getByRole('combobox', { name: '目标模型', exact: true })).toBeDisabled()
      await editor.getByRole('textbox', { name: '业务名称', exact: true }).fill('笔记的标签')
    }
    await editor.getByRole('tab', { name: '数据映射' }).click()
    const composition = editor.getByRole('checkbox', { name: /组合归属/ })
    const owner = editor.getByRole('checkbox', { name: /强制归属/ })
    if (creating) {
      await editor.getByRole('combobox', { name: '关系存储方式' }).selectOption('managed')
      await expect(owner).toHaveCount(0)
      await composition.check()
    } else await expect(composition).toBeDisabled()
    await owner.scrollIntoViewIfNeeded()
    await expect(owner).toBeInViewport()
    if (mode === '已强制') {
      await expect(owner).toBeDisabled()
      await expect(editor.getByText(/停用仅解除本关系的声明/)).toBeVisible()
    } else {
      await expect(owner).not.toBeChecked()
      await owner.focus()
      await expect(owner).toBeFocused()
      await owner.press('Space')
    }
    await expect(owner).toBeChecked()
    await expect(owner).toHaveAccessibleDescription(/任一托管组合关系均可满足.*发布和恢复.*同一事务/)
    const cascade = editor.getByRole('checkbox', { name: '允许级联删除部件' })
    await cascade.scrollIntoViewIfNeeded()
    await expect(cascade).toBeInViewport()
    if (creating) {
      await expect(cascade).not.toBeChecked()
      await owner.press('Tab')
      await expect(cascade).toBeFocused()
      await cascade.press('Space')
    } else await expect(cascade).toBeDisabled()
    await expect(cascade).toBeChecked({ checked: mode !== '已有组合' })
    await expect(cascade).toHaveAccessibleDescription(/每一级组合关系都须开启.*普通删除仍受关联限制/)
    await expect(composition).toBeDisabled()
    const mapping = editor.getByRole('tab', { name: '数据映射' })
    await mapping.press('ArrowLeft')
    await editor.getByRole('tab', { name: '业务定义' }).press('ArrowRight')
    await expect(mapping).toBeFocused()
    await expect(owner).toBeChecked()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    const save = editor.getByRole('button', { name: '保存草稿' })
    await save.scrollIntoViewIfNeeded()
    await expect(save).toBeInViewport()
    await expect(editor.getByRole('button', { name: /发布定义|确认生效状态/ })).toBeDisabled()
    await save.click()
    await expect.poll(() => saved?.link).toMatchObject({ composition: true, requiredOwner: true, sourceSchemaId: 'notes',
      targetSchemaId: 'tags', onDelete: 'restrict', cardinality: '1:N', storageBinding: { mode: 'managed' } })
    if (mode === '已有组合') expect(saved?.link).not.toHaveProperty('cascadeDeleteParts')
    else expect(saved?.link?.cascadeDeleteParts).toBe(true)
    expect(state.errors).toEqual([])
    expect(state.businessRequests).toEqual([])
  })
}
