import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) {
  for (const theme of ['精密白', '深空蓝']) test(`删除回执丢失后按原请求核对 · ${theme} ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    const fixture = await ontologyFixture(page)
    await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { disabledManagedStorageDelete: true } }))
    for (const id of ['tags', 'note-tags']) {
      const current = fixture.current.find(item => item.definition.id === id)!
      current.status = 'disabled'
      if (current.definition.link) current.definition.link.storageBinding = { mode: 'managed' }
      let previews = 0, attempts = 0, commits = 0
      const path = `**/api/metadata/definitions/${id}`
      await page.route(path + '/delete-preview', route => {
        expect(route.request().headers()['if-match']).toBe(`"${current.etag}"`)
        previews++
        if (previews === 1) return route.fulfill({ status: 200, json: {} })
        return route.fulfill({ status: 204 })
      })
      await page.route(path, route => {
        if (route.request().method() !== 'DELETE') return route.fallback()
        attempts++
        expect(route.request().headers()['if-match']).toBe(`"${current.etag}"`)
        if (id === 'note-tags' && attempts === 1) return route.fulfill({ status: 503, json: { message: '删除未确认' } })
        if (fixture.current.includes(current)) {
          fixture.current.splice(fixture.current.indexOf(current), 1)
          commits++
        }
        if (attempts === 1) return route.abort('failed')
        return route.fulfill({ status: 204 })
      })
      await page.goto(`/#models/${id}`)
      await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
      const entry = page.getByRole('button', { name: id === 'tags' ? '删除模型' : '删除关系', exact: true })
      const confirm = page.getByRole('button', { name: '确认删除', exact: true })
      await entry.click()
      await expect(page.getByRole('alert')).toContainText('预期的确认状态')
      await expect(confirm).toHaveCount(0)
      await entry.click()
      await confirm.click()
      const retry = page.getByRole('button', { name: '重试原删除请求', exact: true })
      await expect(retry).toBeVisible()
      const notice = page.getByRole('status').filter({ has: retry })
      await expect(notice.getByRole('button', { name: '关闭', exact: true })).toBeFocused()
      await page.keyboard.press('Tab')
      await expect(retry).toBeFocused()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await page.keyboard.press('Enter')
      await expect(page).not.toHaveURL(new RegExp(`/models/${id}(?:$|[?])`))
      expect([previews, attempts, commits]).toEqual([2, 2, 1])
    }
    expect(fixture.errors).toEqual([])
    expect(fixture.unexpected).toEqual([])
  })
}

for (const status of [403, 404, 409, 412]) test(`删除重试返回 ${status} 时保留编辑页`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const current = fixture.current.find(item => item.definition.id === 'status')!
  current.status = 'disabled'
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { disabledEnumDelete: true } }))
  await page.route('**/api/metadata/definitions/status/delete-preview', route => route.fulfill({ status: 204 }))
  let attempts = 0
  await page.route('**/api/metadata/definitions/status', route => {
    if (route.request().method() !== 'DELETE') return route.fallback()
    attempts++
    if (attempts === 1) return route.fulfill({ status: 200, json: {} })
    return route.fulfill({ status, json: { message: '无法确认原删除请求' } })
  })
  await page.goto('/#models/status')
  await page.getByRole('button', { name: '删除枚举' }).click()
  await page.getByRole('button', { name: '确认删除' }).click()
  const retry = page.getByRole('button', { name: '重试原删除请求' })
  await retry.click()
  await expect(page.getByRole('alert')).toContainText('无法确认原删除请求')
  await expect(retry).toHaveCount(0)
  await expect(page).toHaveURL(/#models\/status$/)
  expect(attempts).toBe(2)
  expect(fixture.errors).toEqual([])
  expect(fixture.unexpected).toEqual([])
})
