import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) test(`模型与关系可在 ${width}px 核对并恢复存储`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: {
    definitions: ['schema', 'link'], lifecycle: ['draft', 'active', 'disabled'],
    storageRecovery: true, managedLinkLifecycle: true, managedSchemaLifecycle: true, callableLifecyclePreview: true,
  } }))
  for (const id of ['tags', 'note-tags']) {
    const record = fixture.current.find(item => item.definition.id === id)!
    const active = id === 'tags'
    record.status = active ? 'active' : 'disabled'
    if (record.definition.link) record.definition.link.storageBinding = { mode: 'managed' }
    let matches = false
    let repairs = 0
    await page.route(`**/api/metadata/definitions/${id}/storage-recovery?*`, async route => {
      const req = route.request()
      expect(new URL(req.url()).searchParams.get('status')).toBe(record.status)
      expect(req.headers()['if-match']).toBe('"' + record.etag + '"')
      if (req.method() === 'POST') {
        repairs++
        matches = true
        // The first response is lost after the write. A fresh GET should
        // confirm the result without submitting the write again.
        if (repairs === 1) return route.fulfill({ status: 503, json: { message: '请重新核对存储状态' } })
        return route.fulfill({ json: record })
      }
      return route.fulfill({ json: {
        definitionId: id, targetStatus: record.status, storageStatus: active === matches ? 'ready' : 'lifecycle_paused',
      } })
    })
    await page.goto(`/#models/${id}`)
    const check = page.getByRole('button', { name: '核对存储状态', exact: true })
    const dialog = page.getByRole('dialog', { name: '核对存储状态' })
    const confirm = dialog.getByRole('button', { name: active ? '确认恢复存储' : '确认暂停存储' })
    for (const theme of ['精密白', '深空蓝']) {
      await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
      matches = false
      await check.focus()
      await page.keyboard.press('Enter')
      await expect(dialog).toBeFocused()
      await expect(confirm).toBeVisible()
      expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
      await page.keyboard.press('Escape')
      await expect(check).toBeFocused()
      await check.click()
      await confirm.click()
      if (theme === '精密白') {
        await expect(dialog.getByRole('alert')).toBeVisible()
        await expect(confirm).toHaveCount(0)
        await dialog.getByRole('button', { name: '重新核对' }).click()
      }
      await expect(dialog.getByRole('status')).toHaveText(active ? '定义已生效，存储已就绪。' : '定义已停用，存储已暂停。')
      await dialog.getByRole('button', { name: '关闭', exact: true }).click()
      await expect(check).toBeFocused()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
    }
    expect(repairs).toBe(2)
  }
  expect(fixture.errors).toEqual([])
  expect(fixture.unexpected).toEqual([])
})
