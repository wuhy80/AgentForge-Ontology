import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const changeKind of [undefined, 'metadata-v1', 'alteration-v1', 'retirement-v1', 'removal-v1', 'copy-v1', 'abstract-v1', 'reparent-v1']) for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`继承族预览与原计划恢复 ${changeKind ?? '追加'} ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const root = fixture.current.find(item => item.definition.id === 'notes')!
  if (changeKind === 'removal-v1') root.definition.schema!.properties[0].deprecated = true
  if (changeKind === 'reparent-v1') { root.definition.schema!.baseSchemaRef = { id: 'old-parent' }; root.definition.schema!.ancestorIds = ['old-parent']; root.definition.schema!.properties[0].inheritedFrom = 'old-parent' }
  const draft = structuredClone(root); draft.status = 'draft'; draft.hasCurrent = true; draft.etag = 'family-draft'
  if (changeKind === 'metadata-v1') draft.definition.schema!.properties[0].name = '记录标题'
  else if (changeKind === 'alteration-v1') draft.definition.schema!.properties[0].dataType = 'text'
  else if (changeKind === 'copy-v1') draft.definition.schema!.properties.push({ id: 'new-description', name: '标题副本', dataType: 'string', nullable: true, backfillFromFieldId: root.definition.schema!.properties[0].id })
  else if (changeKind === 'reparent-v1') { draft.definition.schema!.baseSchemaRef = { id: 'new-parent' }; draft.definition.schema!.ancestorIds = ['new-parent']; draft.definition.schema!.retainedDeclarations = [{ kind: 'field', id: draft.definition.schema!.properties[0].id, declaredBy: 'old-parent', retainedBy: 'notes' }, { kind: 'droppedField', id: 'historic-gone', declaredBy: 'old-parent', retainedBy: 'notes' }]; draft.definition.schema!.properties.push({ id: 'new-parent-field', name: '新父字段', dataType: 'string', nullable: true, inheritedFrom: 'new-parent' }) }
  else if (changeKind === 'abstract-v1') draft.definition.schema!.abstract = true
  else if (changeKind === 'retirement-v1') draft.definition.schema!.properties[0].deprecated = true
  else if (changeKind === 'removal-v1') { draft.definition.schema!.droppedFieldIds = [draft.definition.schema!.properties[0].id]; draft.definition.schema!.properties.splice(0, 1) }
  else draft.definition.schema!.properties.push({ id: 'new-description', name: '补充说明', dataType: 'string', nullable: true })
  fixture.drafts.push(draft)
  const members = ['notes', 'motor', 'pump', 'robot', 'sensor', 'cross-category'].map((id, index) => ({ definitionId: id, name: ['笔记', '电机', '水泵', '机器人', '传感器', '跨分类模型'][index], previousETag: `old-${id}`, etag: `new-${id}`, status: 'preview', statements: changeKind === 'copy-v1' ? ['ALTER TABLE managed ADD COLUMN copied VARCHAR(255) NULL;', 'UPDATE managed SET copied=source, etag=UUID() WHERE tenant_id=?;'] : changeKind === 'metadata-v1' || changeKind === 'retirement-v1' || changeKind === 'abstract-v1' ? [] : [changeKind === 'removal-v1' ? `ALTER TABLE model_${id.replaceAll('-', '_')} DROP COLUMN legacy;` : changeKind === 'alteration-v1' ? `ALTER TABLE model_${id.replaceAll('-', '_')} MODIFY COLUMN title TEXT, DROP INDEX title_index, ADD INDEX title_index (other_field);` : `ALTER TABLE model_${id.replaceAll('-', '_')} ADD COLUMN new_description VARCHAR(255) NULL;`] }))
  const ancestors = changeKind === 'reparent-v1' ? [{ definitionId: 'old-parent', name: '原设备父类', etag: 'old-parent-context', role: 'old-ancestor' }, { definitionId: 'new-parent', name: '新资源父类', etag: 'new-parent-context', role: 'new-ancestor' }] : undefined
  const publication = { ancestors, id: 'family-operation', tenantId: root.definition.tenantId, rootId: 'notes', planETag: 'family-plan', changeKind, status: 'activation_pending', error: '全体定义已提交，等待统一激活', members: members.map(member => ({ ...member, status: 'prepared' })) }
  const imagePrefix = changeKind?.replace('-v1', '') ?? 'family'
  const actions: string[] = []
  let statusReads = 0
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { definitions: ['schema'], lifecycle: ['draft', 'active'], schemaModes: ['schema_2_db'], storageLayouts: ['single'], schemaInheritance: true, schemaFamilyMigrations: true, schemaFamilyChanges: ['safe-additions', 'metadata-v1', 'alteration-v1', 'retirement-v1', 'removal-v1', 'copy-v1', 'abstract-v1', 'reparent-v1'], schemaMigrations: { addFields: true, addIndexes: true, fieldAlteration: true, fieldDeprecation: true, destructive: false } } }))
  await page.route('**/api/metadata/definitions/notes/family-*', async route => {
    const request = route.request(), path = new URL(request.url()).pathname
    actions.push(path)
    expect(request.headers()['x-csrf-token']).toBe('fixture-csrf')
    expect(request.headers()['if-match']).toBe('"family-draft"')
    if (path.endsWith('/family-preview')) { expect(request.postData()).toBeNull(); return route.fulfill({ json: { rootId: 'notes', etag: 'family-plan', changeKind, members, ancestors } }) }
    expect(request.postDataJSON()).toEqual({ planETag: 'family-plan' })
    root.definition = structuredClone(draft.definition); root.etag = 'new-notes'; fixture.drafts.splice(0)
    return route.fulfill({ status: 503, json: { error: { code: 'activation_pending', message: '等待统一激活' }, publication } })
  })
  await page.route('**/api/metadata/schema-family-publications/**', async route => {
    const request = route.request(); actions.push(new URL(request.url()).pathname)
    if (request.method() === 'GET') {
      if (++statusReads === 1) return route.fulfill({ status: 403, json: { error: { code: 'schema_family_forbidden', message: '继承族范围无权或不可用' }, publication: { ...publication, members: [], ancestors: [] } } })
      return route.fulfill({ json: publication })
    }
    expect(request.headers()['if-match']).toBe('"family-plan"'); expect(request.headers()['x-csrf-token']).toBe('fixture-csrf')
    expect(request.postData()).toBeNull()
    return route.fulfill({ json: { ...publication, status: 'succeeded', error: '', members: members.map(member => ({ ...member, status: 'ready' })) } })
  })
  await page.setViewportSize({ width, height: 950 }); await page.goto('/#models/notes', { waitUntil: 'domcontentloaded', timeout: 30000 })
  await page.getByRole('button', { name: theme, exact: true }).click()
  if (changeKind === 'abstract-v1') {
    await page.getByRole('tab', { name: '基础信息', exact: true }).click()
    const abstract = page.getByRole('checkbox', { name: /抽象模型：仅用于复用/ })
    await expect(abstract).toBeEnabled(); await expect(abstract).toBeChecked()
    await expect(page.getByRole('combobox', { name: '父模型', exact: true })).toBeEnabled()
    await abstract.focus(); await expect(abstract).toBeFocused()
    await page.screenshot({ path: `.cache/abstract-editor-${width}-${theme}.png` })
  }
  await page.getByRole('button', { name: '预览继承族计划', exact: true }).click()
  let dialog = page.getByRole('dialog', { name: '继承族发布', exact: true })
  await expect(dialog).toContainText('完整影响范围：6 个模型'); await expect(dialog).toContainText('跨分类模型')
  const memberList = dialog.locator('.schema-family-members')
  await memberList.focus(); await expect(memberList).toBeFocused()
  if (width === 390) {
    await memberList.press('ArrowRight')
    await expect.poll(() => memberList.evaluate(element => element.scrollLeft)).toBeGreaterThan(0)
    await memberList.evaluate(element => { element.scrollLeft = 0 })
  }
  await memberList.press('End')
  await expect(dialog.getByText('跨分类模型', { exact: true })).toBeInViewport()
  await memberList.press('Home')
  await memberList.evaluate(element => { element.scrollLeft = 0 })
  if (changeKind === 'metadata-v1') {
    await expect(dialog).toContainText('仅更新定义，不修改表结构或业务记录')
    await expect(dialog).toContainText('整个族仍会短暂停止读写')
    await expect(dialog.getByText('没有存储语句', { exact: true })).toHaveCount(6)
  } else if (changeKind === 'alteration-v1') {
    await expect(dialog.getByText('无损扩型与索引字段切换', { exact: true })).toBeVisible()
    await expect(dialog).toContainText('保存修改前请重新读取记录')
    await expect(dialog).toContainText('仅切换索引字段时不轮换记录凭证')
    await dialog.getByText('1 条存储语句', { exact: true }).first().click()
    await expect(dialog).toContainText('MODIFY COLUMN title TEXT, DROP INDEX title_index')
    await expect(dialog.getByText('仅更新定义，不修改表结构或业务记录', { exact: true })).toHaveCount(0)
  } else if (changeKind === 'copy-v1') {
    await expect(dialog.getByText('逐模型复制一次，保留来源字段', { exact: true })).toBeVisible()
    await expect(dialog).toContainText('后代不继承持续复制规则')
    await dialog.getByText('2 条存储语句', { exact: true }).first().click()
    await expect(dialog).toContainText('UPDATE managed SET copied=source')
  } else if (changeKind === 'reparent-v1') {
    await expect(dialog.getByText('更换父模型，保留全部旧字段和来源', { exact: true })).toBeVisible()
    await dialog.getByText('核对新旧祖先与固定摘要', { exact: true }).click()
    await expect(dialog.getByRole('table', { name: '换父祖先上下文' })).toContainText('原设备父类')
    await expect(dialog.getByRole('table', { name: '换父祖先上下文' })).toContainText('新资源父类')
    await dialog.getByText('核对新旧祖先与固定摘要', { exact: true }).click()
  } else if (changeKind === 'abstract-v1') {
    await expect(dialog.getByText('仅转换根模型的抽象性质', { exact: true })).toBeVisible()
    await expect(dialog).toContainText('不会自动删除或移动记录')
    await expect(dialog.getByText('没有存储语句', { exact: true })).toHaveCount(6)
  } else if (changeKind === 'retirement-v1') {
    await expect(dialog.getByText('先退役，保留已有值', { exact: true })).toBeVisible()
    await expect(dialog).toContainText('不能在同一份计划中退役并删除')
    await expect(dialog.getByText('没有存储语句', { exact: true })).toHaveCount(6)
  } else if (changeKind === 'removal-v1') {
    await expect(dialog.getByText('永久移除已退役普通列', { exact: true })).toBeVisible()
    await expect(dialog).toContainText('不会清除变更历史或备份中的既有内容')
    await dialog.getByText('1 条存储语句', { exact: true }).first().click()
    await expect(dialog).toContainText('DROP COLUMN legacy')
  }
  const confirm = dialog.getByRole('button', { name: changeKind === 'removal-v1' ? '确认移除整个继承族的列' : '确认发布整个继承族', exact: true })
  await expect(confirm).toBeDisabled()
  await expect(dialog.getByRole('checkbox', { name: '我已核对完整影响范围，确认统一发布以上模型', exact: true })).not.toBeChecked()
  await dialog.getByRole('checkbox', { name: '我已核对完整影响范围，确认统一发布以上模型', exact: true }).check()
  if (changeKind === 'removal-v1') {
    const removalConfirm = dialog.getByRole('checkbox', { name: '我确认永久移除全部受影响模型中的这些列和值，并理解此操作不能撤回', exact: true })
    await expect(removalConfirm).not.toBeChecked(); await expect(confirm).toBeDisabled()
    await removalConfirm.check()
  }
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
  if (changeKind === 'reparent-v1') { await expect(dialog.getByText('原设备父类', { exact: true })).toHaveCount(0); await expect(dialog.getByText('新资源父类', { exact: true })).toHaveCount(0) }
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
  if (changeKind === 'metadata-v1') await expect(page.getByRole('table', { name: '对象属性列表', exact: true })).toContainText('记录标题')
  if (changeKind === 'alteration-v1') await expect(page.getByRole('table', { name: '对象属性列表', exact: true }).getByRole('row', { name: /标题.*长文本/ })).toBeVisible()
  if (changeKind === 'retirement-v1') await expect(page.getByRole('table', { name: '对象属性列表', exact: true })).toContainText('已退役')
  if (changeKind === 'removal-v1') await expect(page.getByRole('table', { name: '对象属性列表', exact: true }).getByText('标题', { exact: true })).toHaveCount(0)
  expect(actions.filter(path => path.endsWith('/family-publish'))).toHaveLength(1)
  expect(actions.filter(path => path.endsWith('/resume'))).toHaveLength(1)
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
