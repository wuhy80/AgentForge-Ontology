import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { ScheduleRequest, ScheduleSummary } from '../src/lib/types'

for (const width of [1440, 390]) test(`周期规则在 ${width}px 可创建、核对重试和停止`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  const record = fixture.current.find(({ definition }) => definition.id === 'normalize')!
  record.definition.function!.input = [{ id: 'title-input', name: '标题', dataType: 'string' }]
  await page.route('**/api/execution/capabilities', (route) => route.fulfill({ json: {
    invocation: true, async: true, synchronous: true, runtimes: ['javascript'], scheduleModes: ['interval', 'daily', 'weekly', 'cron'],
    scheduleBacklogPolicies: ['coalesce', 'skip_missed', 'catch_up'], maxScheduleDelegationDays: 90,
  } }))
  const rules: ScheduleSummary[] = []
  const created = new Map<string, { body: ScheduleRequest; id: string }>()
  const requests: { body: ScheduleRequest; key: string }[] = []
  await page.route('**/api/execution/invocations', (route) => route.fulfill({ json: { data: [] } }))
  await page.route('**/api/execution/invocations/cron-job', (route) => route.fulfill({ json: {
    id: 'cron-job', definitionName: '周期任务样例', status: 'succeeded', attempt: 1, createdAt: '2030-03-17T18:00:00Z', output: { result: true },
  } }))
  await page.route('**/api/execution/schedules', (route) => {
    if (route.request().method() === 'GET') return route.fulfill({ json: { data: rules } })
    const body: ScheduleRequest = route.request().postDataJSON()
    const key = route.request().headers()['idempotency-key']
    expect(key).toBeTruthy()
    requests.push({ body, key })
    const previous = created.get(key)
    if (previous) {
      expect(body).toEqual(previous.body)
      return route.fulfill({ json: rules.find((rule) => rule.id === previous.id) })
    }
    const id = crypto.randomUUID()
    const timing = body.cron ? { cron: body.cron } : body.calendar ? { calendar: body.calendar } : { everySeconds: body.everySeconds! }
    const rule = { ...timing, definitionId: body.definitionId, backlogPolicy: body.backlogPolicy, delegationDays: body.delegationDays, id, nextAt: 1900000000, expiresAt: 1900003600 }
    rules.push(rule)
    created.set(key, { body, id })
    if (body.calendar?.weekday) return route.fulfill({ status: 503, json: { code: 'unavailable', message: '请用原请求重试' } })
    return route.fulfill({ status: 201, json: rule })
  })
  await page.route('**/api/execution/schedules/*', (route) => {
    expect(route.request().method()).toBe('DELETE')
    const index = rules.findIndex((rule) => route.request().url().endsWith('/' + rule.id))
    expect(index).toBeGreaterThanOrEqual(0)
    rules.splice(index, 1)
    return route.fulfill({ status: 204 })
  })
  for (const theme of ['精密白', '深空蓝']) {
    await page.goto('/#models/normalize')
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '打开运行面板' }).click()
    const runner = page.getByRole('region', { name: '运行当前定义', exact: true })
    await runner.getByLabel('标题的传入方式').selectOption('value')
    await runner.getByRole('textbox').fill('周期样例')
    const create = page.getByRole('button', { name: '创建周期规则', exact: true })
    await create.focus()
    await page.keyboard.press('Enter')
    const dialog = page.getByRole('dialog', { name: '创建周期规则' })
    const frequency = dialog.getByLabel('重复方式')
    await expect(frequency).toBeFocused()
    expect(await frequency.evaluate((el) => el.clientWidth > 175 && el.clientHeight >= 36)).toBe(true)
    await expect(dialog.getByLabel('间隔秒数')).toHaveValue('300')
    const backlog = dialog.getByLabel('积压处理')
    await expect(backlog).toHaveValue('coalesce')
    await frequency.selectOption('daily')
    await expect(dialog.getByLabel('触发星期')).toHaveCount(0)
    await frequency.selectOption('weekly')
    await dialog.getByLabel('触发星期').selectOption('7')
    await dialog.getByLabel('当地时间').fill('17:45')
    await dialog.getByLabel('时区').fill('Asia/Shanghai')
    expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    await dialog.getByRole('button', { name: '保存周期规则' }).click()
    await expect(dialog.getByRole('alert')).toContainText('请用原请求重试')
    await dialog.getByRole('button', { name: '保存周期规则' }).click()
    await expect(dialog).toBeHidden()
    await expect(page.getByRole('status').filter({ hasText: '周期规则已创建' })).toBeVisible()
    expect(requests.at(-1)).toEqual(requests.at(-2))
    const input = { 'title-input': '周期样例' }
    expect(requests.at(-1)?.body).toEqual({ definitionId: 'normalize', input, calendar: { at: '17:45', weekday: 7, timeZone: 'Asia/Shanghai' } })
    await create.click()
    const daily = theme === '精密白'
    if (daily) {
      await frequency.selectOption('daily')
      await dialog.getByLabel('时区').fill('UTC')
    }
    await backlog.selectOption('skip_missed')
    await expect(backlog).toHaveAccessibleDescription(/全部跳过/)
    await dialog.getByRole('button', { name: '保存周期规则' }).click()
    await expect(dialog).toBeHidden()
    expect(requests.at(-1)?.body).toEqual({ definitionId: 'normalize', input, backlogPolicy: 'skip_missed', ...(daily ? { calendar: { at: '09:00', timeZone: 'UTC' } } : { everySeconds: 300 }) })
    await create.click()
    await frequency.selectOption('cron')
    await frequency.press('Tab')
    const expression = dialog.getByRole('textbox', { name: 'CRON 表达式' })
    await expect(expression).toBeFocused()
    await expect(expression).toHaveAccessibleDescription(/星期/)
    await expect(dialog.getByLabel('当地时间')).toHaveCount(0)
    await expression.fill('0,30 9-17 * * 1-5')
    await dialog.getByLabel('时区').fill('Asia/Shanghai')
    await dialog.getByLabel('时区').press('Tab')
    await expect(backlog).toBeFocused()
    await backlog.selectOption('catch_up')
    await dialog.getByRole('checkbox', { name: '委托到期前持续执行' }).focus()
    await page.keyboard.press('Space')
    await dialog.getByLabel('委托天数').fill('45')
    await expect(backlog).toHaveAccessibleDescription(/保留该期/)
    expect(await dialog.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    await dialog.getByRole('button', { name: '保存周期规则' }).click()
    await expect(dialog).toBeHidden()
    expect(requests.at(-1)?.body).toEqual({ definitionId: 'normalize', input, delegationDays: 45, backlogPolicy: 'catch_up', cron: { expression: '0,30 9-17 * * 1-5', timeZone: 'Asia/Shanghai' } })
    const cronRule = rules.find(rule => !!rule.cron)!
    cronRule.lastTrigger = { outcome: theme === '精密白' ? 'waiting_queue' : 'waiting_overlap', dueAt: 1900000000, retryAt: 1900000015 }
    rules.find(rule => !rule.invalid && rule.backlogPolicy === 'skip_missed')!.lastTrigger = { outcome: 'missed', dueAt: 1899999000 }
    rules.find(rule => !!rule.calendar?.weekday)!.lastTrigger = { outcome: 'retrying', dueAt: 1900000000, retryAt: 1900000015 }
    rules.push({ id: 'invalid-rule', invalid: true, nextAt: 1900000000, expiresAt: 1900003600 })
    await page.goto('/#jobs')
    const section = page.getByRole('region', { name: '周期规则' })
    const cron = section.getByRole('listitem').filter({ hasText: 'CRON 0,30 9-17 * * 1-5（Asia/Shanghai）' })
    await expect(cron).toContainText('按计划逐期补跑')
    await expect(cron).toContainText('本人委托 · 45 天')
    await expect(cron).toContainText(theme === '精密白' ? '等待队列空位' : '等待上次任务结束')
    await expect(section.getByRole('listitem').filter({ hasText: '跳过积压批次' })).toContainText('已跳过积压的所有周期')
    await expect(cron).toContainText('下次重试')
    await expect(cron).not.toContainText('下次触发')
    await expect(cron.getByRole('button', { name: '查看本次任务' })).toHaveCount(0)
    cronRule.lastTrigger = { outcome: 'queued', dueAt: 1900000000, jobId: 'cron-job' }
    await section.getByRole('button', { name: '刷新规则' }).click()
    const openJob = cron.getByRole('button', { name: '查看本次任务' })
    await openJob.focus()
    await openJob.press('Enter')
    const detail = page.getByRole('dialog', { name: '周期任务样例' })
    await expect(detail).toContainText('"result": true')
    await detail.press('Escape')
    await expect(openJob).toBeFocused()
    const invalid = section.getByRole('listitem').filter({ hasText: '规则配置损坏' })
    await expect(invalid).toContainText('invalid-rule')
    await expect(invalid).not.toContainText('下次触发')
    await invalid.getByRole('button', { name: '停止规则' }).focus()
    await page.keyboard.press('Enter')
    const invalidDialog = page.getByRole('dialog', { name: '停止周期规则' })
    await expect(invalidDialog).toContainText('规则配置损坏')
    await invalidDialog.getByRole('button', { name: '确认停止规则' }).click()
    await expect(invalid).toHaveCount(0)
    const row = section.getByRole('listitem').filter({ hasText: '每周日 17:45（Asia/Shanghai）' })
    await expect(row).toContainText('暂时无法核对会话、权限或定义')
    await expect(row).toContainText('下次重试')
    await expect(row).toContainText('normalize')
    expect(await section.evaluate((el) => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
    await row.getByRole('button', { name: '停止规则' }).click()
    const stop = page.getByRole('dialog', { name: '停止周期规则' })
    await stop.getByRole('button', { name: '返回' }).click()
    await expect(row).toBeVisible()
    await row.getByRole('button', { name: '停止规则' }).click()
    await stop.getByRole('button', { name: '确认停止规则' }).click()
    await expect(row).toHaveCount(0)
    const second = section.getByRole('listitem').filter({ hasText: daily ? '每天 09:00（UTC）' : '每 300 秒' })
    await second.getByRole('button', { name: '停止规则' }).click()
    await stop.getByRole('button', { name: '确认停止规则' }).click()
    await expect(second).toHaveCount(0)
    await expect(cron).toContainText('下次触发')
    await cron.getByRole('button', { name: '停止规则' }).click()
    await expect(stop).toContainText('CRON 0,30')
    await expect(stop).toContainText('撤销本规则的委托')
    await stop.getByRole('button', { name: '确认停止规则' }).click()
    await expect(cron).toHaveCount(0)
    await page.reload()
    await expect(section).toContainText('暂无周期规则')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
  }
  expect(fixture.errors).toEqual([])
  expect(fixture.unexpected).toEqual([])
})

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
  await expect(page.getByRole('button', { name: '创建周期规则' })).toHaveCount(0)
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
    invocation: true, async: true, asyncWriteActions: true, dataWriteTransactions: true, scheduleModes: ['interval', 'daily', 'weekly'],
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
  await expect(runner.getByRole('button', { name: '创建周期规则' })).toHaveCount(0)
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

for (const width of [1440, 390]) test(`任务详情在 ${width}px 按已记录的时间展示领取过程`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  const createdAt = '2026-12-06T02:03:04.000000000Z'
  const firstClaimedAt = '2026-12-06T02:03:06.123456789Z'
  const finishedAt = '2026-12-06T02:03:08.000000000Z'
  const jobs = [
    { id: 'waiting', definitionName: '等待处理', status: 'queued', attempt: 0, createdAt },
    { id: 'done', definitionName: '已领取两次', status: 'succeeded', attempt: 2, createdAt, firstClaimedAt, finishedAt },
    { id: 'legacy', definitionName: '历史结果', status: 'succeeded', attempt: 1, createdAt, finishedAt },
  ]
  await page.route('**/api/execution/invocations', route => route.fulfill({ json: { data: jobs.map(job => ({
    id: job.id, definitionName: job.definitionName, kind: 'function', status: job.status, attempt: job.attempt, createdAt, finishedAt: job.finishedAt,
  })) } }))
  await page.route('**/api/execution/invocations/*', route => {
    const job = jobs.find(job => route.request().url().endsWith('/' + job.id))!
    return route.fulfill({ status: job.status === 'queued' ? 202 : 200, json: job })
  })
  await page.goto('/#jobs')
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    for (const job of jobs) {
      const row = page.getByRole('listitem').filter({ hasText: job.definitionName })
      const open = row.getByRole('button', { name: '查看详情' })
      await open.focus()
      await page.keyboard.press('Enter')
      const dialog = page.getByRole('dialog', { name: job.definitionName })
      await expect(dialog).toBeFocused()
      const times = dialog.locator('time')
      const expected = [job.createdAt, job.firstClaimedAt, job.finishedAt].filter(Boolean)
      await expect(times).toHaveCount(expected.length)
      expect(await times.evaluateAll(nodes => nodes.map(node => node.getAttribute('datetime')))).toEqual(expected)
      await expect(dialog.getByText('首次领取', { exact: false })).toHaveCount(job.firstClaimedAt ? 1 : 0)
      await expect(dialog.getByText('结束时间', { exact: false })).toHaveCount(job.finishedAt ? 1 : 0)
      expect(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth + 1)).toBe(true)
      await page.keyboard.press('Tab')
      await expect(dialog.getByRole('button', { name: '关闭对话框' })).toBeFocused()
      await page.keyboard.press('Escape')
      await expect(dialog).toBeHidden()
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
  }
  expect(fixture.errors).toEqual([])
  expect(fixture.unexpected).toEqual([])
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
