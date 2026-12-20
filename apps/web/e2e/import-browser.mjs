import { chromium } from 'playwright'
import { expect } from '@playwright/test'

let input = ''
for await (const chunk of process.stdin) input += chunk
const fixture = JSON.parse(input)
const base = new URL(fixture.origin)
if (base.hostname !== '127.0.0.1' || base.protocol !== 'https:') throw new Error('Expected isolated TLS gateway')

let stage = 'launch'
const browser = await chromium.launch({ channel: 'msedge' })
try {
  const context = await browser.newContext({ ignoreHTTPSErrors: true, viewport: { width: 1440, height: 1000 } })
  await context.route(url => url.origin !== base.origin, route => route.abort())
  const page = await context.newPage()
  page.setDefaultTimeout(8000)
  stage = 'login'
  await page.goto(base.origin + '/#query')
  await page.getByLabel('租户', { exact: true }).fill(fixture.tenant)
  await page.getByLabel('用户名', { exact: true }).fill('admin')
  await page.getByLabel('密码', { exact: true }).fill(fixture.password)
  await page.getByRole('button', { name: '登录', exact: true }).click()
  stage = 'category'
  await page.getByLabel('当前分类').selectOption(fixture.category)
  stage = 'visual query'
  await page.getByRole('tab', { name: '可视化查询', exact: true }).click()
  await page.getByLabel('查询模型', { exact: true }).selectOption(fixture.model)
  stage = 'import dialog'
  await page.getByRole('button', { name: 'CSV 导入任务', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '文件导入任务', exact: true })
  stage = 'upload workbook'
  await dialog.getByLabel('CSV 或 Excel 文件', { exact: true }).setInputFiles({
    name: '双工作表.xlsx', mimeType: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
    buffer: Buffer.from(fixture.workbook, 'base64'),
  })
  const sheet = dialog.getByRole('combobox', { name: '工作表', exact: true })
  stage = 'empty cover sheet'
  await expect(dialog.getByText(/所选工作表需要第一行表头/)).toBeVisible()
  await dialog.getByLabel('指定工作表名称').fill('业务数据')
  await dialog.getByRole('button', { name: '预览指定工作表' }).click()
  await expect(sheet).toHaveValue('业务数据')
  stage = 'reselect after sheet error'
  await sheet.selectOption('首页')
  await expect(dialog.getByText(/所选工作表需要第一行表头/)).toBeVisible()
  await expect(dialog.getByRole('table', { name: '文件1 原始数据' })).toHaveCount(0)
  await sheet.selectOption('业务数据')
  stage = 'sheet and fields'
  await expect(dialog.getByLabel('文件1 第2行第2列')).toHaveValue('9007199254740993.001')
  await dialog.getByLabel('文件1 第1列用途').selectOption(fixture.title)
  await dialog.getByLabel('文件1 第2列用途').selectOption(fixture.amount)
  stage = 'link mapping'
  await dialog.getByLabel('文件1 第3列用途').selectOption('link:' + fixture.link + ':out')
  await dialog.getByLabel('文件1 第3列匹配字段').selectOption(fixture.code)
  const check = dialog.getByRole('button', { name: '核对字段与关联', exact: true })
  const submit = dialog.getByRole('button', { name: '开始导入', exact: true })
  stage = 'ambiguous match'
  const [response] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname.endsWith('/import-match')),
    check.click(),
  ])
  if (response.status() !== 200 || (await response.json()).matches?.[0]?.status !== 'ambiguous') throw new Error()
  stage = 'ambiguous match display'
  await expect(dialog.getByText(/匹配到多个/)).toBeVisible()
  await expect(submit).toBeDisabled()
  stage = 'correct source cell'
  await dialog.getByLabel('文件1 第2行第3列').fill('唯一')
  await check.click()
  await expect(dialog.getByRole('table', { name: '文件1 关联核对' })).toContainText(fixture.target)
  stage = 'submit and lose reply'
  const sent = []
  await page.route(base.origin + '/api/data/csv-imports', async route => {
    if (route.request().method() !== 'POST') return route.continue()
    sent.push({ key: route.request().headers()['idempotency-key'], body: route.request().postData() })
    if (sent.length !== 1) return route.continue()
    // Let Data accept the real task. Drop only the browser's first response.
    const response = await route.fetch({ maxRedirects: 0 })
    if (response.status() !== 202) return route.fulfill({ response })
    await route.abort('failed')
  })
  await submit.click()
  await dialog.getByRole('button', { name: '重试原提交', exact: true }).click()
  stage = 'worker completion'
  await expect(dialog.getByText('已完成 · 已处理 1 / 1 块', { exact: true })).toBeVisible({ timeout: 18000 })
  await expect(dialog.getByRole('table', { name: '文件1 关联核对' })).toHaveCount(0)
  await expect(submit).toBeDisabled()
  stage = 'replay identity'
  if (sent.length !== 2 || !sent[0].key || sent[0].key !== sent[1].key || sent[0].body !== sent[1].body) throw new Error()
} catch {
  // Do not copy error traces, input, response bodies or session data to logs.
  process.stdout.write(stage)
  process.exitCode = 1
} finally {
  await browser.close()
}
