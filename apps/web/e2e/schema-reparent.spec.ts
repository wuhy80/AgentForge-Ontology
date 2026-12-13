import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`更换父类保存后核对原字段来源 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const root = fixture.current.find(item => item.definition.id === 'notes')!
  const original = structuredClone(root.definition.schema!.properties[0])
  const oldParent = structuredClone(root), newParent = structuredClone(root)
  oldParent.definition.id = 'old-resource'; oldParent.definition.name = '原设备父类'; oldParent.etag = 'old-resource-current'
  oldParent.definition.schema!.properties = [original]; oldParent.definition.schema!.droppedFieldIds = ['historic-gone']
  newParent.definition.id = 'new-resource'; newParent.definition.name = '新资源父类'; newParent.etag = 'new-resource-current'
  newParent.definition.schema!.properties = [{ id: 'new-field', name: '新资源属性', dataType: 'string', nullable: true }]
  fixture.current.push(oldParent, newParent)
  root.definition.schema!.baseSchemaRef = { id: 'old-resource' }; root.definition.schema!.ancestorIds = ['old-resource']
  root.definition.schema!.properties[0].inheritedFrom = 'old-resource'
  root.definition.schema!.inheritedDroppedFields = [{ fieldId: 'historic-gone', inheritedFrom: 'old-resource' }]
  let saved = false
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { definitions: ['schema'], schemaInheritance: true, schemaModes: ['schema_2_db'], storageLayouts: ['single'], schemaFamilyMigrations: true, schemaFamilyChanges: ['safe-additions', 'reparent-v1'] } }))
  await page.route('**/api/metadata/definitions/notes/draft', async route => {
    if (route.request().method() !== 'PUT') return route.fallback()
    const input = route.request().postDataJSON()
    expect(input.schema.baseSchemaRef).toEqual({ id: 'new-resource' })
    expect(input.schema.ancestorIds).toBeUndefined(); expect(input.schema.retainedDeclarations).toBeUndefined(); expect(input.schema.inheritedDroppedFields).toBeUndefined()
    expect(input.schema.properties.every((field: { inheritedFrom?: string }) => !field.inheritedFrom)).toBe(true)
    expect(route.request().headers()['if-match']).toBe('"notes-current"')
    const draft = structuredClone(root)
    draft.status = 'draft'; draft.hasCurrent = true; draft.etag = 'reparent-draft'
    draft.definition.schema = { ...input.schema, ancestorIds: ['new-resource'], properties: [
      { id: 'new-field', name: '新资源属性', dataType: 'string', nullable: true, inheritedFrom: 'new-resource' },
      ...input.schema.properties, { ...original, inheritedFrom: 'old-resource' },
    ], retainedDeclarations: [{ kind: 'field', id: original.id, declaredBy: 'old-resource', retainedBy: 'notes' }, { kind: 'droppedField', id: 'historic-gone', declaredBy: 'old-resource', retainedBy: 'notes' }] }
    fixture.drafts.splice(0, fixture.drafts.length, draft); saved = true
    return route.fulfill({ json: draft })
  })
  await page.setViewportSize({ width, height: 950 }); await page.goto('/#models/notes')
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('tab', { name: '基础信息', exact: true }).click()
  const parent = page.getByRole('combobox', { name: '父模型', exact: true })
  await expect(parent).toBeEnabled(); await expect(parent).toHaveValue('old-resource')
  await parent.selectOption('new-resource')
  await expect(page.getByText(/不会自动删除旧列或按同名接管/)).toBeVisible()
  const save = page.getByRole('button', { name: '保存草稿', exact: true })
  await save.focus(); await expect(save).toBeFocused(); await page.keyboard.press('Enter')
  await expect.poll(() => saved).toBe(true)
  await page.getByRole('tab', { name: '基础信息', exact: true }).click()
  await page.getByText('核对换父后保留的声明', { exact: true }).click()
  const retained = page.getByRole('table', { name: '换父保留的声明' })
  await expect(retained).toContainText('原设备父类'); await expect(retained).toContainText('本模型'); await expect(retained).toContainText('historic-gone')
  await expect(retained.getByRole('button')).toHaveCount(0)
  await page.getByText('核对换父后保留的声明', { exact: true }).focus()
  await expect(page.getByText('核对换父后保留的声明', { exact: true })).toBeFocused()
  await page.screenshot({ path: `.cache/reparent-editor-${width}-${theme}.png` })
  await page.getByRole('tab', { name: '属性配置', exact: true }).click()
  const properties = page.getByRole('table', { name: '对象属性列表' })
  await expect(properties).toContainText('继承自 原设备父类')
  await expect(properties).toContainText('新资源属性')
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(fixture.unexpected).toEqual([]); expect(fixture.errors).toEqual([])
})
