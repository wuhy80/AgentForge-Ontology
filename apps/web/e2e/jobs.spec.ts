import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'

test('从函数运行面板提交后台任务', async ({ page }) => {
  await ontologyFixture(page)
  await page.route('**/api/execution/capabilities', route => route.fulfill({ json: {
    invocation: true, async: true, synchronous: true, runtimes: ['javascript'],
  } }))
  let submitted: unknown
  await page.route('**/api/execution/invocations', async (route) => {
    submitted = route.request().postDataJSON()
    return route.fulfill({ status: 202, json: { id: 'job-run', definitionId: 'normalize', status: 'queued', mode: 'current' } })
  })
  await page.goto('/#models/normalize')
  await page.getByRole('button', { name: '打开运行面板' }).click()
  await page.getByRole('button', { name: '后台运行', exact: true }).click()
  await expect(page.getByText('已排队，可在我的任务查看')).toBeVisible()
  expect(submitted).toEqual({ definitionId: 'normalize', input: {}, async: true })
})

for (const width of [1440, 390]) test(`写入动作后台提交在 ${width}px 下按原意图恢复`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  const record = fixture.current.find(({ definition }) => definition.id === 'summarize')!
  record.definition.action!.sideEffects = 'dataWrite'
  record.definition.action!.dataWrite = [{ schemaId: 'notes', operations: ['create'] }]
  await page.route('**/api/execution/capabilities', route => route.fulfill({ json: {
    invocation: true, async: true, asyncWriteActions: true, dataWriteTransactions: true,
    synchronous: true, runtimes: ['python'],
  } }))
  const requests: { body: unknown; key: string | undefined }[] = []
  const run = { id: 'write-job', definitionId: 'summarize', mode: 'current' }
  await page.route('**/api/execution/invocations', route => {
    requests.push({ body: route.request().postDataJSON(), key: route.request().headers()['idempotency-key'] })
    return requests.length === 1
      ? route.fulfill({ status: 202, json: { ...run, status: 'queued' } })
      : route.fulfill({ json: { ...run, status: 'succeeded', transaction: { committed: true, operationCount: 1 } } })
  })
  await page.route('**/api/execution/invocations/write-job', route => route.fulfill({
    status: 202, json: { ...run, status: 'committing', transaction: { committed: false, operationCount: 1 } },
  }))
  await page.goto('/#models/summarize')
  const runner = page.getByRole('region', { name: '运行当前定义', exact: true })
  await runner.getByRole('button', { name: '打开运行面板' }).click()
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    const button = runner.getByRole('button', { name: '后台运行' })
    await button.focus()
    await expect(button).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  }
  await runner.getByRole('button', { name: '后台运行' }).click()
  await expect(runner.getByText('已排队，可在我的任务查看')).toBeVisible()
  await expect(runner.getByRole('button', { name: '运行', exact: true })).toBeDisabled()
  await runner.getByRole('button', { name: '核对运行结果' }).click()
  await runner.getByRole('button', { name: '恢复本次提交' }).click()
  await expect(runner.getByText('已提交 1 条业务写入。')).toBeVisible()
  expect(requests).toHaveLength(2)
  expect(requests[0].key).toBeTruthy()
  expect(requests[1]).toEqual(requests[0])
})

test('任务自动刷新在页面隐藏时暂停', async ({ page }) => {
  await ontologyFixture(page)
  let requests = 0
  let completed = false
  await page.route('**/api/execution/invocations', route => {
    requests++
    return route.fulfill({ json: { data: [{
      id: 'poll-job', definitionName: '待刷新任务', kind: 'function', status: completed ? 'succeeded' : 'queued',
      attempt: 1, createdAt: '2026-11-22T10:00:00Z',
    }] } })
  })
  await page.clock.install()
  await page.goto('/#jobs')
  const item = page.getByRole('listitem').filter({ hasText: '待刷新任务' })
  await expect(item).toContainText('排队中')
  const beforePause = requests
  await page.evaluate(() => {
    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'hidden' })
    document.dispatchEvent(new Event('visibilitychange'))
  })
  await page.clock.runFor(6_000)
  expect(requests).toBe(beforePause)
  completed = true
  await page.evaluate(() => {
    Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'visible' })
    document.dispatchEvent(new Event('visibilitychange'))
  })
  await page.clock.runFor(6_000)
  await expect(item).toContainText('成功')
})

for (const width of [1440, 390]) test(`任务列表在 ${width}px 下可分页、查看并取消`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  let status = 'queued'
  const job = () => ({ id: 'job-one', definitionName: '计算摘要', kind: 'function', status, attempt: 0, createdAt: '2026-11-22T10:00:00Z' })
  await page.route('**/api/execution/invocations**', async (route) => {
    const url = new URL(route.request().url())
    if (url.pathname.endsWith('/job-one')) {
      if (route.request().method() === 'DELETE') status = 'canceled'
      return route.fulfill({ json: job() })
    }
    if (url.searchParams.has('cursor')) return route.fulfill({ json: { data: [{ ...job(), id: 'job-two', definitionName: '旧任务', status: 'succeeded' }] } })
    return route.fulfill({ json: { data: [job()], nextCursor: 'cursor' } })
  })
  await page.goto('/#jobs')
  const row = page.getByRole('listitem').filter({ hasText: '计算摘要' })
  await expect(row).toContainText('排队中')
  await page.getByRole('button', { name: '加载更多' }).click()
  await expect(page.getByText('旧任务', { exact: true })).toBeVisible()
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    await row.getByRole('button', { name: '查看详情' }).focus()
    await expect(row.getByRole('button', { name: '查看详情' })).toBeFocused()
    await page.keyboard.press('Enter')
    const detail = page.getByRole('dialog', { name: '计算摘要' })
    await expect(detail).toBeVisible()
    await detail.getByRole('button', { name: '关闭对话框' }).click()
  }
  await row.getByRole('button', { name: '取消任务' }).click()
  await page.getByRole('button', { name: '确认取消任务' }).click()
  await expect(row).toContainText('已取消')
  await page.reload()
  await expect(row).toContainText('已取消')
  expect(fixture.errors).toEqual([])
  expect(fixture.unexpected).toEqual([])
})
