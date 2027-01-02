import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`继承族发布响应丢失后查找原操作 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const root = fixture.current.find(item => item.definition.id === 'notes')!
  const draft = structuredClone(root)
  draft.status = 'draft'
  draft.hasCurrent = true
  draft.etag = 'family-draft'
  draft.definition.schema!.properties.push({ id: 'description', name: '补充说明', dataType: 'string', nullable: true })
  fixture.drafts.push(draft)
  const planETag = 'a1b2c3d4'.repeat(8)
  const operation = '12345678-1234-4321-8123-123456789abc'
  const members = ['笔记', '读书笔记', '学习笔记', '课程笔记', '研究笔记', '实验笔记', '项目笔记', '会议笔记'].map((name, index) => ({
    definitionId: index ? `notes-${index}` : 'notes', name, previousETag: index ? `old-${index}` : root.etag,
    etag: index ? `new-${index}` : draft.etag, status: 'preview', statements: [`ALTER TABLE notes_${index} ADD COLUMN description VARCHAR(255) NULL`],
  }))
  const publication = (status: string) => ({
    id: operation, tenantId: root.definition.tenantId, rootId: 'notes', planETag, status,
    members: members.map(({ definitionId, name, previousETag, etag }) => ({ definitionId, name, previousETag, etag, status })),
  })
  const actions: string[] = []
  const output = `../../.cache/family-lookup/${width}-${theme}`
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: {
    definitions: ['schema'], lifecycle: ['draft', 'active'], schemaModes: ['schema_2_db'], storageLayouts: ['single'],
    schemaInheritance: true, schemaFamilyMigrations: true, schemaFamilyChanges: ['safe-additions'], schemaMigrations: { addFields: true },
  } }))
  await page.route('**/api/metadata/definitions/notes/family-*', async route => {
    const request = route.request()
    const url = new URL(request.url())
    if (url.pathname.endsWith('/family-publication')) {
      actions.push('lookup')
      expect(request.method()).toBe('GET')
      expect(request.postData()).toBeNull()
      expect(url.search).toBe(`?planETag=${planETag}`)
      if (actions.length === 3) return route.fulfill({ status: 409, json: { code: 'schema_family_ambiguous', message: '存在多条匹配的继承族发布记录，请按操作标识核对' } })
      return route.fulfill({ json: publication('activation_pending') })
    }
    expect(request.method()).toBe('POST')
    expect(request.headers()['if-match']).toBe('"family-draft"')
    if (url.pathname.endsWith('/family-preview')) {
      actions.push('preview')
      return route.fulfill({ json: { rootId: 'notes', etag: planETag, members } })
    }
    expect(url.pathname).toMatch(/\/family-publish$/)
    expect(request.postDataJSON()).toEqual({ planETag })
    actions.push('publish')
    root.definition = structuredClone(draft.definition)
    root.etag = draft.etag
    fixture.drafts.splice(0)
    return route.abort('failed')
  })
  await page.route('**/api/metadata/schema-family-publications/**', route => {
    const request = route.request()
    expect(request.method()).toBe('POST')
    expect(new URL(request.url()).pathname).toBe(`/api/metadata/schema-family-publications/${operation}/resume`)
    expect(request.headers()['if-match']).toBe(`"${planETag}"`)
    expect(request.headers()['x-csrf-token']).toBe('fixture-csrf')
    expect(request.postData()).toBeNull()
    actions.push('resume')
    return route.fulfill({ json: publication('succeeded') })
  })
  await page.setViewportSize({ width, height: 950 })
  await page.goto('/#models/notes', { waitUntil: 'domcontentloaded', timeout: 30000 })
  await page.getByRole('button', { name: theme, exact: true }).click()
  await page.getByRole('button', { name: '预览继承族计划', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '继承族发布', exact: true })
  await dialog.getByRole('checkbox', { name: /我已核对完整影响范围/ }).check()
  await dialog.getByRole('button', { name: '确认发布整个继承族', exact: true }).click()
  const lookup = dialog.getByRole('button', { name: '查找原操作', exact: true })
  const resume = dialog.getByRole('button', { name: '继续原计划', exact: true })
  await expect(lookup).toBeEnabled()
  await lookup.focus()
  await expect(lookup).toBeFocused()
  await lookup.press('Enter')
  await expect(dialog.getByRole('alert')).toContainText(/多条|不唯一/)
  await expect(resume.and(dialog.locator(':enabled'))).toHaveCount(0)
  expect(actions).toEqual(['preview', 'publish', 'lookup'])
  await lookup.focus()
  await dialog.screenshot({ path: `${output}-ambiguous.png` })
  await lookup.press('Enter')
  await expect(dialog).toContainText('等待全体激活')
  await expect(dialog).toContainText(operation)
  const list = dialog.locator('.schema-family-members')
  await list.focus()
  await expect(list).toBeFocused()
  if (width === 390) {
    await list.press('ArrowRight')
    await expect.poll(() => list.evaluate(element => element.scrollLeft)).toBeGreaterThan(0)
    await list.evaluate(element => { element.scrollLeft = 0 })
  }
  await list.press('End')
  await expect(dialog.getByText('会议笔记', { exact: true })).toBeInViewport()
  await list.press('Home')
  await expect(resume).toBeEnabled()
  await resume.focus()
  await expect(resume).toBeFocused()
  await dialog.screenshot({ path: `${output}-pending.png` })
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await resume.press('Enter')
  await expect(page.getByText('继承族发布已完成，全部模型已统一生效。', { exact: true })).toBeVisible()
  expect(actions).toEqual(['preview', 'publish', 'lookup', 'lookup', 'resume'])
  expect(fixture.errors).toEqual([])
  expect(fixture.unexpected).toEqual([])
})
