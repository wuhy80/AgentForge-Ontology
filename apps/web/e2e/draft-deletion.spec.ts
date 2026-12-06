import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const id of ['tags', 'note-tags', 'status', 'summarize', 'normalize']) {
  for (const width of [1440, 390]) test(`${id} 在 ${width}px 可放弃草稿并回到当前态`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    const fixture = await ontologyFixture(page)
    await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { discardPublishedDraft: true } }))
    const current = fixture.current.find(item => item.definition.id === id)!
    const draft = { status: 'draft' as const, etag: id + '-pending', definition: { ...current.definition, name: current.definition.name + '修改草稿' } }
    fixture.drafts.push(draft)
    await page.route(`**/api/metadata/definitions/${id}/draft`, route => {
      if (route.request().method() !== 'DELETE') return route.fallback()
      expect(route.request().headers()['if-match']).toBe(`"${draft.etag}"`)
      expect(fixture.drafts).toContain(draft)
      fixture.drafts.splice(fixture.drafts.indexOf(draft), 1)
      return route.fulfill({ status: 204 })
    })
    await page.goto(`/#models/${id}`)
    const button = page.getByRole('button', { name: '放弃修改草稿', exact: true })
    const dialog = page.getByRole('dialog', { name: '放弃修改草稿' })
    for (const theme of ['深空蓝', '精密白']) {
      await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
      await button.focus()
      await page.keyboard.press('Enter')
      await expect(dialog).toContainText(draft.definition.name)
      await expect(dialog).toBeFocused()
      expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await dialog.getByRole('button', { name: '取消' }).click()
      await expect(button).toBeFocused()
      expect(fixture.drafts).toContain(draft)
    }
    await button.click()
    await dialog.getByRole('button', { name: '确认放弃' }).click()
    await expect(button).toHaveCount(0)
    await expect(page.getByText('当前生效', { exact: true }).first()).toBeVisible()
    expect(fixture.drafts).not.toContain(draft)
    expect(fixture.errors).toEqual([])
  })
}

test('草稿撤销冲突后重新载入同事保存的内容', async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const current = fixture.current.find(item => item.definition.id === 'status')!
  const draft = { ...current, status: 'draft' as const, etag: 'old-draft' }
  fixture.drafts.push(draft)
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { discardPublishedDraft: true } }))
  let attempts = 0
  await page.route('**/api/metadata/definitions/status/draft', route => {
    if (route.request().method() !== 'DELETE') return route.fallback()
    attempts++
    expect(route.request().headers()['if-match']).toBe('"old-draft"')
    fixture.drafts[fixture.drafts.indexOf(draft)] = {
      ...draft, etag: 'new-draft', definition: { ...current.definition, name: '同事刚保存的枚举' },
    }
    return route.fulfill({ status: 412, json: { error: { code: 'etag_mismatch', message: '草稿已发生变化' } } })
  })
  await page.goto('/#models/status')
  const discard = page.getByRole('button', { name: '放弃修改草稿', exact: true })
  await discard.click()
  await page.getByRole('button', { name: '确认放弃' }).click()
  await expect(discard).toBeDisabled()
  await page.getByRole('button', { name: '载入最新内容' }).click()
  await page.getByRole('button', { name: '确认载入' }).click()
  await expect(page.getByLabel('业务名称', { exact: true })).toHaveValue('同事刚保存的枚举')
  await expect(discard).toBeEnabled()
  expect(attempts).toBe(1)
})

test('服务未声明撤销能力时保留已有修改草稿', async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const current = fixture.current.find(item => item.definition.id === 'status')!
  fixture.drafts.push({ ...current, status: 'draft', etag: 'edit', definition: { ...current.definition, name: '旧服务草稿' } })
  await page.goto('/#models/status')
  await expect(page.getByLabel('业务名称', { exact: true })).toHaveValue('旧服务草稿')
  await expect(page.getByRole('button', { name: '放弃修改草稿' })).toHaveCount(0)
})

for (const outcome of ['响应丢失后重试', '撤销后出现新草稿']) test(outcome + '时重新核对服务器内容', async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const current = fixture.current.find(item => item.definition.id === 'status')!
  const draft = { ...current, status: 'draft' as const, etag: 'original', definition: { ...current.definition, name: '准备撤销的修改' } }
  fixture.drafts.push(draft)
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { discardPublishedDraft: true } }))
  let attempts = 0
  await page.route('**/api/metadata/definitions/status/draft', route => {
    if (route.request().method() !== 'DELETE') return route.fallback()
    attempts++
    expect(route.request().headers()['if-match']).toBe('"original"')
    if (attempts === 2) return route.fulfill({ status: 404, json: { code: 'not_found' } })
    fixture.drafts.splice(fixture.drafts.indexOf(draft), 1)
    if (outcome === '响应丢失后重试') return route.abort('failed')
    fixture.drafts.push({ ...draft, etag: 'replacement', definition: { ...current.definition, name: '稍后保存的修改' } })
    return route.fulfill({ status: 204 })
  })
  await page.goto('/#models/status')
  const discard = page.getByRole('button', { name: '放弃修改草稿' })
  await discard.click()
  await page.getByRole('button', { name: '确认放弃' }).click()
  if (outcome === '响应丢失后重试') {
    await expect(page.getByRole('alert')).toContainText('无法连接服务')
    await discard.click()
    await page.getByRole('button', { name: '确认放弃' }).click()
    await expect(discard).toHaveCount(0)
    await expect(page.getByLabel('业务名称', { exact: true })).toHaveValue(current.definition.name)
    expect(attempts).toBe(2)
  } else {
    await expect(page.getByLabel('业务名称', { exact: true })).toHaveValue('稍后保存的修改')
    await expect(discard).toBeEnabled()
    expect(attempts).toBe(1)
  }
})

for (const kind of ['schema', 'link', 'enum', 'managed-schema', 'managed-link', 'action', 'function']) for (const width of [1440, 390]) test(`定义删除在 ${kind} ${width}px 下需要预览与确认`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  if (kind === 'link') {
    const definition = { ...fixture.current.find(item => item.definition.id === 'note-tags')!.definition, id: 'draft-only' }
    await page.route('**/api/metadata/definitions/draft-only/draft', route => route.fulfill({ json: { definition, status: 'draft', etag: 'draft-only' } }))
  }
  const publishedId = { enum: 'status', 'managed-schema': 'tags', 'managed-link': 'note-tags', action: 'summarize', function: 'normalize' }[kind]
  const id = publishedId ?? 'draft-only'
  const entryName = { enum: '删除枚举', 'managed-schema': '删除模型', 'managed-link': '删除关系', action: '删除动作', function: '删除函数' }[kind] ?? '删除草稿'
  const current = fixture.current.find(item => item.definition.id === publishedId)
  if (current) {
    current.status = 'disabled'
    if (current.definition.link) current.definition.link.storageBinding = { mode: 'managed' }
  }
  const etag = current?.etag ?? 'draft-only'
  let deleted = false
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { unpublishedDraftDelete: true, disabledEnumDelete: true, disabledManagedStorageDelete: true, disabledCallableDelete: true } }))
  await page.route(`**/api/metadata/definitions/${id}/delete-preview`, async route => {
    expect(route.request().method()).toBe('GET')
    expect(route.request().headers()['if-match']).toBe(`"${etag}"`)
    await route.fulfill({ status: 204 })
  })
  await page.route(`**/api/metadata/definitions/${id}`, async route => {
    if (route.request().method() !== 'DELETE') return route.fallback()
    if (current) fixture.current.splice(fixture.current.indexOf(current), 1)
    expect(route.request().headers()['if-match']).toBe(`"${etag}"`)
    deleted = true
    await route.fulfill({ status: 204 })
  })
  await page.route('**/api/metadata/definitions?*', route => {
    if (deleted && new URL(route.request().url()).searchParams.get('view') === 'draft') return route.fulfill({ json: { data: [], hasMore: false } })
    return route.fallback()
  })
  await page.goto(`/#models/${id}`)
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    const entry = page.getByRole('button', { name: entryName, exact: true })
    await entry.focus()
    await page.keyboard.press('Enter')
    const cancel = page.getByRole('button', { name: '取消', exact: true })
    await expect(cancel).toBeFocused()
    await expect(page.getByRole('button', { name: '确认删除', exact: true })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await cancel.click()
    expect(deleted).toBe(false)
  }
  await page.getByRole('button', { name: entryName, exact: true }).click()
  await page.getByRole('button', { name: '确认删除', exact: true }).click()
  await expect(page).not.toHaveURL(new RegExp(`/models/${id}(?:$|[?])`))
  await expect(page.getByRole('heading', { name: '未发布的秘密模型' })).toHaveCount(0)
  expect(deleted).toBe(true)
})
