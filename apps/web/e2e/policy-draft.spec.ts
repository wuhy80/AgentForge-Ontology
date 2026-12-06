import { expect, test } from '@playwright/test'
import type { PolicyRecord } from '../src/lib/types'
import { ontologyFixture } from './fixtures/ontology'

for (const width of [1440, 390]) test(`管理员在 ${width}px 核对并放弃策略草稿`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  fixture.administrator = true
  let policy: PolicyRecord = { current: { rules: [] }, draft: { rules: [] }, canDiscardDraft: true, state: 'effective', etag: 'saved' }
  let deletes = 0
  await page.route('**/api/metadata/admin/**', route => {
    const url = new URL(route.request().url())
    if (url.pathname.endsWith('/policy/draft')) {
      expect(route.request().method()).toBe('DELETE')
      expect(route.request().headers()['if-match']).toBe('"' + policy.etag + '"')
      deletes++
      if (deletes === 1) {
        policy = { ...policy, etag: 'concurrent-save' }
        return route.fulfill({ status: 412, json: { code: 'precondition_failed', message: '策略内容已改变' } })
      }
      policy = { current: policy.current, state: policy.state, etag: 'discarded' }
      return route.fulfill({ json: policy })
    }
    expect(route.request().method()).toBe('GET')
    return route.fulfill({ json: url.pathname.endsWith('/policy') ? policy : { data: [], hasMore: false } })
  })
  await page.goto('/#admin')
  await page.getByRole('tab', { name: '权限策略' }).click()
  const discard = page.getByRole('button', { name: '放弃策略草稿', exact: true })
  const dialog = page.getByRole('dialog', { name: '放弃策略草稿' })
  for (const theme of ['深空蓝', '精密白']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await discard.focus()
    await page.keyboard.press('Enter')
    await expect(dialog).toBeFocused()
    await expect(dialog.getByRole('button', { name: '确认放弃' })).toBeInViewport()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await page.keyboard.press('Escape')
    await expect(discard).toBeFocused()
  }
  expect(deletes).toBe(0)
  await discard.click()
  await dialog.getByRole('button', { name: '确认放弃' }).click()
  await expect(discard).toBeDisabled()
  await page.getByRole('button', { name: '重新读取策略（放弃本地修改）' }).click()
  await discard.click()
  await dialog.getByRole('button', { name: '确认放弃' }).click()
  await expect(page.getByText('策略草稿已放弃。', { exact: true })).toBeVisible()
  await expect(discard).toHaveCount(0)
  await expect(page.getByRole('button', { name: '使策略生效' })).toBeDisabled()
  expect(deletes).toBe(2)
  expect(fixture.errors).toEqual([])
})
