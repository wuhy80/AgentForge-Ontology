import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import catalog from '../src/features/help/catalog.generated.json' with { type: 'json' }

for (const width of [1440, 390]) for (const theme of ['深空蓝', '精密白']) test(`图文帮助、搜索、引用与降级 ${width}px ${theme}`, async ({ page }) => {
  const fixture = await ontologyFixture(page)
  let available = true, fail = false
  const asked: unknown[] = []
  const article = catalog.articles.find(article => article.id === 'history')!
  const section = article.sections.find(section => section.id === 'restore')!
  const source = { id: 'history#restore', articleId: article.id, sectionId: section.id, title: `${article.title} · ${section.title}`, text: section.text, digest: 'fixture-digest' }
  await page.route('**/api/metadata/help', route => route.fulfill({ json: { revision: catalog.revision, aiAvailable: available } }))
  await page.route('**/api/metadata/help/ask', route => {
    expect(route.request().headers()['x-csrf-token']).toBe('fixture-csrf')
    asked.push(route.request().postDataJSON())
    if (fail) return route.fulfill({ status: 503, json: { code: 'help_ai_unavailable', message: '帮助AI连接失败或超时，请使用普通搜索' } })
    return route.fulfill({ json: { revision: catalog.revision, status: 'answered', passages: [{ sourceId: source.id, quote: source.text.slice(0, 60) }], sources: [source], suggestions: [source] } })
  })
  await page.setViewportSize({ width, height: 1000 })
  await page.goto('/#help/getting-started', { waitUntil: 'domcontentloaded' })
  await page.getByRole('button', { name: theme, exact: true }).click()
  const help = page.locator('.help-center')
  await expect(help.getByRole('heading', { name: '从登录到第一条记录', level: 2 })).toBeVisible()
  if (width === 390) await expect(help.getByText('全部主题', { exact: true })).toBeVisible()
  await help.getByRole('button', { name: /^放大：/ }).click()
  const dialog = page.getByRole('dialog', { name: '查看帮助配图' })
  await expect(dialog.getByRole('img')).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(dialog).toHaveCount(0)
  await expect(help.getByRole('button', { name: /^放大：/ })).toBeFocused()
  await help.getByLabel('搜索帮助文档').fill('恢复删除记录')
  await help.getByRole('article').getByRole('link', { name: /选择恢复字段/ }).click()
  await expect(page).toHaveURL(/#help\/history\/restore$/)
  await expect(help.locator('#help-section-restore')).toBeFocused()
  await expect(help.getByRole('img')).toBeVisible()
  await help.getByLabel('你想完成什么操作？').fill('如何恢复记录？')
  await help.getByRole('button', { name: '询问帮助AI', exact: true }).click()
  await expect(help.getByText('可参考以下帮助原文', { exact: true })).toBeVisible()
  expect(asked).toEqual([{ question: '如何恢复记录？', revision: catalog.revision }])
  await help.locator('.help-answer a').first().click()
  await expect(help.locator('#help-section-restore')).toBeFocused()
  await help.getByRole('heading', { name: '帮助中心', exact: true }).scrollIntoViewIfNeeded()
  await help.screenshot({ path: `.cache/help-center-${width}-${theme}.png` })
  await help.getByLabel('搜索帮助文档').fill('性能指标')
  await help.getByRole('article').getByRole('link', { name: /性能指标与实测基线.*查询与对象写入/ }).click()
  await expect(page).toHaveURL(/#help\/performance\/data$/)
  await expect(help.locator('#help-section-data')).toBeFocused()
  await expect(help.getByRole('article')).toContainText('4,320 次 HTTP 请求')
  await expect(help.getByRole('article')).toContainText('HTTP 429')
  await expect(help.getByRole('article')).toContainText('454,244 行来自预处理语句')
  await expect(help.getByRole('article')).toContainText('2,325/2,587')
  await expect(help.getByRole('article')).toContainText('HTTP 500')
  const resources = help.getByRole('table', { name: '万行热点的 CPU 和数据库读写' })
  await expect(resources.getByRole('row', { name: /^4 / })).toContainText('6,913,536')
  const steady = help.getByRole('table', { name: '万行热点三轮复验' })
  await expect(steady.getByRole('row', { name: /^完整热点关系 / })).toContainText('288/319')
  await expect(help.getByRole('article')).toContainText('5,220 次 HTTP')
  await expect(help.getByRole('article')).toContainText('5,578 条记录')
  const writes = help.getByRole('table', { name: '双 Worker 托管写入三轮复验' })
  await expect(writes.getByRole('row', { name: /^3 · 轻 / })).toContainText('1,706/1,879')
  const drain = help.getByRole('table', { name: '双 Worker 的排队和排空时间' })
  await expect(drain.getByRole('row', { name: /^3 / })).toContainText('1.68 秒')
  const curve = help.getByRole('table', { name: '四进程每秒两个场景的复验' })
  await expect(curve.getByRole('row', { name: /^4 进程 · 第 3 轮 / })).toContainText('322/355')
  const rate = help.getByRole('table', { name: '提高后台写入提交频率' })
  await expect(rate.getByRole('row', { name: /^4 · 热 / })).toContainText('1,919/2,044')
  await expect(help.getByRole('article')).toContainText('限流 71 项')
  const comparison = help.getByRole('region', { name: '不同 Worker 数的短测' })
  const table = comparison.getByRole('table', { name: '不同 Worker 数的短测' })
  await expect(table.getByRole('columnheader', { name: '热租户 P95/P99' })).toBeVisible()
  await expect(table.getByRole('row', { name: /^4 / })).toContainText('2,325/2,587')
  await comparison.scrollIntoViewIfNeeded()
  await comparison.focus()
  await expect(comparison).toBeFocused()
  await comparison.screenshot({ path: `.cache/help-metrics-${width}-${theme}.png` })
  if (width === 390) {
    const first = table.getByRole('rowheader', { name: '4', exact: true })
    const x = (await first.boundingBox())!.x
    await comparison.press('ArrowRight')
    await expect.poll(() => comparison.evaluate(el => el.scrollLeft)).toBeGreaterThan(0)
    await comparison.evaluate(el => { el.scrollLeft = el.scrollWidth })
    await expect(table.getByRole('cell', { name: '1.01 秒' })).toBeInViewport()
    expect(Math.abs((await first.boundingBox())!.x - x)).toBeLessThan(2)
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  // Every published topic renders its sections and all real picture assets load.
  for (const topic of catalog.articles) {
    await page.goto(`/#help/${topic.id}`)
    await expect(help.getByRole('heading', { name: topic.title, level: 2 })).toBeVisible()
    for (const section of topic.sections) await expect(help.locator(`#help-section-${section.id}`)).toBeAttached()
    for (const image of await help.locator('article img').all()) {
      await image.scrollIntoViewIfNeeded()
      await expect.poll(() => image.evaluate(node => (node as HTMLImageElement).naturalWidth)).toBeGreaterThan(0)
    }
    if (['query', 'evolution'].includes(topic.id)) await help.getByRole('article').screenshot({ path: `.cache/help-${topic.id}-${width}-${theme}.png` })
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
  }
  fail = true
  await help.getByLabel('你想完成什么操作？').fill('导入文件')
  await help.getByRole('button', { name: '询问帮助AI', exact: true }).click()
  await expect(help.getByRole('alert')).toContainText('请使用普通搜索')
  await help.getByLabel('搜索帮助文档').fill('导入Excel')
  await expect(help.getByRole('article')).toContainText('准备与预览文件')
  available = false
  await page.reload()
  await expect(help.getByText('帮助AI尚未配置，普通搜索可直接使用。', { exact: true })).toBeVisible()
  expect(fixture.errors).toEqual([])
})
