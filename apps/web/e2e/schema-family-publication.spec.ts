import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const changeKind of [undefined, 'metadata-v1']) for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`继承族预览与原计划恢复 ${changeKind ?? '追加'} ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const root = fixture.current.find(item => item.definition.id === 'notes')!
  const draft = structuredClone(root); draft.status = 'draft'; draft.hasCurrent = true; draft.etag = 'family-draft'
  if (changeKind) draft.definition.schema!.properties[0].name = '记录标题'
  else draft.definition.schema!.properties.push({ id: 'new-description', name: '补充说明', dataType: 'string', nullable: true })
  fixture.drafts.push(draft)
  const members = ['notes', 'motor', 'pump', 'robot', 'sensor', 'cross-category'].map((id, index) => ({ definitionId: id, name: ['笔记', '电机', '水泵', '机器人', '传感器', '跨分类模型'][index], previousETag: `old-${id}`, etag: `new-${id}`, status: 'preview', statements: changeKind ? [] : [`ALTER TABLE model_${id.replaceAll('-', '_')} ADD COLUMN new_description VARCHAR(255) NULL;`] }))
  const publication = { id: 'family-operation', tenantId: root.definition.tenantId, rootId: 'notes', planETag: 'family-plan', changeKind, status: 'activation_pending', error: '全体定义已提交，等待统一激活', members: members.map(member => ({ ...member, status: 'prepared' })) }
  const imagePrefix = changeKind ? 'metadata' : 'family'
  const actions: string[] = []
  let statusReads = 0
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { definitions: ['schema'], lifecycle: ['draft', 'active'], schemaModes: ['schema_2_db'], storageLayouts: ['single'], schemaInheritance: true, schemaFamilyMigrations: true, schemaFamilyChanges: ['safe-additions', 'metadata-v1'], schemaMigrations: { addFields: true, addIndexes: true, destructive: false } } }))
  await page.route('**/api/metadata/definitions/notes/family-*', async route => {
    const request = route.request(), path = new URL(request.url()).pathname
    actions.push(path)
    expect(request.headers()['x-csrf-token']).toBe('fixture-csrf')
    expect(request.headers()['if-match']).toBe('"family-draft"')
    if (path.endsWith('/family-preview')) { expect(request.postData()).toBeNull(); return route.fulfill({ json: { rootId: 'notes', etag: 'family-plan', changeKind, members } }) }
    expect(request.postDataJSON()).toEqual({ planETag: 'family-plan' })
    root.definition = structuredClone(draft.definition); root.etag = 'new-notes'; fixture.drafts.splice(0)
    return route.fulfill({ status: 503, json: { error: { code: 'activation_pending', message: '等待统一激活' }, publication } })
  })
  await page.route('**/api/metadata/schema-family-publications/**', async route => {
    const request = route.request(); actions.push(new URL(request.url()).pathname)
    if (request.method() === 'GET') {
      if (++statusReads === 1) return route.fulfill({ status: 403, json: { error: { code: 'schema_family_forbidden', message: '继承族范围无权或不可用' }, publication: { ...publication, members: [] } } })
      return route.fulfill({ json: publication })
    }
    expect(request.headers()['if-match']).toBe('"family-plan"'); expect(request.headers()['x-csrf-token']).toBe('fixture-csrf')
    expect(request.postData()).toBeNull()
    return route.fulfill({ json: { ...publication, status: 'succeeded', error: '', members: members.map(member => ({ ...member, status: 'ready' })) } })
  })
  await page.setViewportSize({ width, height: 950 }); await page.goto('/#models/notes', { waitUntil: 'domcontentloaded', timeout: 30000 })
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('button', { name: '预览继承族计划', exact: true }).click()
  let dialog = page.getByRole('dialog', { name: '继承族发布', exact: true })
  await expect(dialog).toContainText('完整影响范围：6 个模型'); await expect(dialog).toContainText('跨分类模型')
  const memberList = dialog.locator('.schema-family-members')
  await memberList.focus(); await expect(memberList).toBeFocused()
  await memberList.press('End')
  await expect(dialog.getByText('跨分类模型', { exact: true })).toBeInViewport()
  await memberList.press('Home')
  if (changeKind) {
    await expect(dialog).toContainText('仅更新定义，不修改表结构或业务记录')
    await expect(dialog).toContainText('整个族仍会短暂停止读写')
    await expect(dialog.getByText('没有存储语句', { exact: true })).toHaveCount(6)
  }
  const confirm = dialog.getByRole('button', { name: '确认发布整个继承族', exact: true })
  await expect(confirm).toBeDisabled()
  await dialog.getByRole('checkbox').check()
  await confirm.focus(); await expect(confirm).toBeFocused()
  await dialog.screenshot({ path: `.cache/${imagePrefix}-preview-${width}-${theme}.png` })
  await page.keyboard.press('Enter')
  await expect(dialog).toContainText('全体定义已提交，等待统一激活')
  await dialog.getByRole('button', { name: '关闭', exact: true }).click()
  await page.getByRole('button', { name: '返回模型列表', exact: true }).click()
  await page.getByRole('button', { name: /笔记.*恢复发布/ }).click()
  await page.getByRole('button', { name: '查看并恢复继承族发布', exact: true }).click()
  dialog = page.getByRole('dialog', { name: '继承族发布', exact: true })
  await dialog.getByRole('button', { name: '刷新状态', exact: true }).click()
  await expect(dialog).toContainText('继承族范围无权或不可用')
  await expect(dialog.getByText('跨分类模型', { exact: true })).toHaveCount(0)
  await expect(dialog).toContainText('family-operation')
  await dialog.screenshot({ path: `.cache/${imagePrefix}-redacted-${width}-${theme}.png` })
  await dialog.getByRole('button', { name: '刷新状态', exact: true }).click()
  await expect(dialog).toContainText('跨分类模型')
  const resume = dialog.getByRole('button', { name: '继续原计划', exact: true })
  await expect(resume).toBeEnabled(); await resume.focus(); await expect(resume).toBeFocused()
  await dialog.screenshot({ path: `.cache/${imagePrefix}-resume-${width}-${theme}.png` })
  await page.keyboard.press('Enter')
  await expect(page.getByText('继承族发布已完成，全部模型已统一生效。', { exact: true })).toBeVisible()
  await expect(page.getByRole('dialog', { name: '继承族发布', exact: true })).toHaveCount(0)
  if (changeKind) await expect(page.getByRole('table', { name: '对象属性列表', exact: true })).toContainText('记录标题')
  expect(actions.filter(path => path.endsWith('/family-publish'))).toHaveLength(1)
  expect(actions.filter(path => path.endsWith('/resume'))).toHaveLength(1)
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
