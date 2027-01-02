import { expect, test } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

const sha256 = 'a1b2c3d4'.repeat(8)
const preview = {
  previewOnly: true, sha256, sourceSha256: 'b'.repeat(64),
  target: { url: 'https://example.test', tenant: 'ontology-explorer-fixture', category: 'knowledge', groupId: 'content', groupName: '内容资产' },
  steps: [{
    name: '馆藏借阅状态', kind: 'enum', action: 'create', description: '', groupId: 'content', id: null,
    values: [{ code: 'available', label: '可借阅' }, { code: 'reserved', label: '已预约' }],
  }],
}

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`本地查看迁移报告 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  const output = `../../.cache/migration-report/${width}-${theme}`
  await page.setViewportSize({ width, height: 900 })
  await page.goto('/#models', { waitUntil: 'domcontentloaded', timeout: 30000 })
  await page.getByRole('button', { name: theme, exact: true }).click()
  const open = page.getByRole('button', { name: '迁移报告', exact: true })
  await open.focus()
  await expect(open).toBeFocused()
  await expect(open).toBeInViewport()
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  await open.press('Enter')
  const dialog = page.getByRole('dialog', { name: '迁移报告', exact: true })
  const input = dialog.getByLabel('选择迁移报告', { exact: true })
  const load = (name: string, data: unknown) => input.setInputFiles({
    name, mimeType: 'application/json', buffer: Buffer.from(JSON.stringify(data)),
  })
  await load('preview.json', preview)
  await expect(dialog).toContainText('馆藏借阅状态')
  await expect(dialog).toContainText('可借阅')
  expect(await dialog.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true)
  await dialog.screenshot({ path: `${output}-preview.png` })
  await load('result.json', { previewOnly: false, sha256, completed: 1 })
  await expect(dialog).toContainText('已完成 1 步')
  expect(await dialog.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true)
  await dialog.screenshot({ path: `${output}-result.png` })
  await expect(dialog).toContainText('两份报告的计划摘要和步骤数一致')
  await load('other.json', { previewOnly: false, sha256: 'c'.repeat(64), completed: 1 })
  await expect(dialog.getByRole('alert')).toContainText('不一致')
  await load('incomplete.json', { previewOnly: false, sha256, completed: 0 })
  await expect(dialog).toContainText('已完成 0 步')
  await expect(dialog.getByRole('alert')).toContainText('不一致')
  await load('invalid.json', {})
  await expect(dialog).toContainText('下方仍为上次载入的报告')
  await load('long.json', { ...preview, steps: Array.from({ length: 40 }, (_, index) => ({ ...preview.steps[0], name: '馆藏分类' + index })) })
  const last = dialog.getByText('馆藏分类39', { exact: true })
  await last.scrollIntoViewIfNeeded()
  await expect(last).toBeInViewport()
  await page.keyboard.press('Escape')
  await expect(dialog).toBeHidden()
  await expect(open).toBeFocused()
  expect(fixture.errors).toEqual([])
  expect(fixture.unexpected).toEqual([])
})
