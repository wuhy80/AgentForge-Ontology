import { test, expect } from '@playwright/test'
import { ontologyFixture } from './fixtures/ontology'
import type { Definition } from '../src/lib/types'

for (const width of [1440, 390]) test(`字段扩型与物理删除在 ${width}px 下保存到草稿`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  const record = fixture.current.find((entry) => entry.definition.id === 'tags')!
  record.definition.schema!.properties.push({ id: 'old', name: '旧说明', deprecated: true, dataType: 'string', nullable: true })
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { schemaMigrations: { addFields: true, fieldAlteration: true } } }))
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions/tags/draft', async route => {
    if (route.request().method() !== 'PUT') return route.fallback()
    saved = route.request().postDataJSON()
    await route.fulfill({ json: { ...record, definition: saved, status: 'draft', hasCurrent: true } })
  })
  await page.goto('/#models/tags')
  await page.getByRole('tab', { name: '属性配置' }).click()
  const dialog = page.getByRole('dialog', { name: '编辑属性' })
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '编辑对象属性第1项' }).click()
    const type = dialog.getByRole('combobox', { name: '对象属性第1项类型' })
    await type.selectOption('longtext')
    await dialog.getByRole('button', { name: theme === '精密白' ? '取消' : '应用修改', exact: true }).click()
    await page.getByRole('button', { name: '编辑对象属性第2项' }).click()
    const drop = dialog.getByRole('button', { name: '将此字段加入删除计划' })
    await drop.focus()
    await expect(drop).toBeFocused()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
    if (theme === '精密白') await dialog.getByRole('button', { name: '取消', exact: true }).click()
    else await page.keyboard.press('Enter')
  }
  await page.getByRole('button', { name: '保存草稿' }).click()
  await expect.poll(() => saved?.schema?.droppedFieldIds).toEqual(['old'])
  expect(saved?.schema?.properties.map(field => field.dataType)).toEqual(['longtext'])
})

for (const width of [1440, 390]) test(`字段退役影响在 ${width}px 下可查看`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  const record = fixture.current.find((entry) => entry.definition.id === 'tags')!
  record.definition.schema!.properties.push({ id: 'old-price', name: '旧价格', dataType: 'int64', deprecated: true })
  await page.route('**/api/metadata/definitions/tags/preview', route => route.fulfill({ json: {
    status: 'preview', operationId: 'preview', fieldRetirement: [
      { fieldId: 'old-price', savedQuery: false, calculation: false, permissionPolicy: true, csvImport: true, index: true, scanIncomplete: false },
    ],
  } }))
  await page.goto('/#models/tags')
  const preview = page.getByRole('button', { name: '预览计划' })
  await preview.focus()
  await expect(preview).toBeFocused()
  await page.keyboard.press('Enter')
  const impact = page.getByRole('region', { name: '字段退役影响' })
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await impact.scrollIntoViewIfNeeded()
    await expect(impact.getByText('旧价格')).toBeVisible()
    await expect(impact.getByText('仍有权限策略引用此字段。')).toBeVisible()
    await expect(impact.getByText('未完成的 CSV 导入仍将写入此字段。')).toBeVisible()
    await expect(impact.getByText('候选模型的索引仍使用此字段。')).toBeVisible()
    await expect(impact.getByText('本次检查未发现阻断。')).toHaveCount(0)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  }
})

for (const width of [1440, 390]) test(`已发布虚拟计算输入可在 ${width}px 下切换`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  const record = fixture.current.find((entry) => entry.definition.id === 'tags')!
  record.definition.schema!.properties.push(
    { id: 'old-price', name: '旧价格', dataType: 'int64' },
    { id: 'new-price', name: '新价格', dataType: 'int64' },
    { id: 'total', name: '合计', dataType: 'decimal', precision: 20, scale: 0, nullable: true, readOnly: true,
      calculation: { strategy: 'virtual', expression: { op: 'add', args: [{ fieldId: 'old-price' }, { fieldId: 'old-price' }] } } },
  )
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: { schemaMigrations: { addFields: true, virtualOperandSwitch: true } } }))
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions/tags/draft', async route => {
    if (route.request().method() !== 'PUT') return route.fallback()
    saved = route.request().postDataJSON()
    await route.fulfill({ json: { ...record, definition: { ...record.definition, ...saved }, status: 'draft', hasCurrent: true } })
  })
  await page.goto('/#models/tags')
  await page.getByRole('tab', { name: '属性配置' }).click()
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '编辑对象属性第4项' }).click()
    const dialog = page.getByRole('dialog', { name: '编辑属性' })
    await expect(dialog.getByRole('combobox', { name: '运算', exact: true })).toBeDisabled()
    const input = dialog.getByRole('combobox', { name: '输入属性 1', exact: true })
    await input.focus()
    await expect(input).toBeFocused()
    await input.selectOption('new-price')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
    await dialog.getByRole('button', { name: theme === '精密白' ? '取消' : '应用修改', exact: true }).click()
  }
  await page.getByRole('button', { name: '保存草稿' }).click()
  await expect.poll(() => saved?.schema?.properties.at(-1)?.calculation?.expression.args[0].fieldId).toBe('new-price')
})

for (const width of [1440, 390]) test(`字段复制回填与退役标记在 ${width}px 下保存`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  const current = fixture.current.find((entry) => entry.definition.id === 'tags')!
  await page.route('**/api/metadata/capabilities', route => route.fulfill({ json: {
    schemaMigrations: { addFields: true, addIndexes: true, copyBackfill: true, fieldDeprecation: true },
  } }))
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions/tags/draft', async route => {
    if (route.request().method() !== 'PUT') return route.fallback()
    saved = route.request().postDataJSON()
    await route.fulfill({ json: { ...current, definition: { ...current.definition, ...saved }, status: 'draft', hasCurrent: true } })
  })
  await page.goto('/#models/tags')
  await page.getByRole('tab', { name: '属性配置' }).click()
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '添加属性', exact: true }).click()
    const dialog = page.getByRole('dialog', { name: '添加属性' })
    await dialog.getByLabel('对象属性第2项名称').fill('新名称')
    await dialog.getByLabel('对象属性第2项类型').selectOption('text')
    const source = dialog.getByLabel('已有记录回填来源')
    await source.focus()
    await expect(source).toBeFocused()
    await source.selectOption('tags-title')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1)).toBe(true)
    if (theme === '精密白') await dialog.getByRole('button', { name: '取消' }).click()
    else await dialog.getByRole('button', { name: '添加属性', exact: true }).click()
  }
  await page.getByRole('button', { name: '编辑对象属性第1项' }).click()
  const old = page.getByRole('dialog', { name: '编辑属性' })
  await old.getByLabel('标记为退役').check()
  await old.getByRole('button', { name: '应用修改' }).click()
  await expect(page.getByText('已退役', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '保存草稿' }).click()
  await expect.poll(() => saved?.schema?.properties[1]?.backfillFromFieldId).toBe('tags-title')
  expect(saved?.schema?.properties[0]).toMatchObject({ id: 'tags-title', deprecated: true })
})

for (const strategy of ['virtual', 'stored_sync'] as const) for (const width of [1440, 390]) test(`计算属性 ${strategy} 在 ${width}px 下按稳定字段保存`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  const record = fixture.current.find((entry) => entry.definition.id === 'tags')!
  record.definition.schema!.properties.push(
    { id: 'amount', name: '金额', dataType: 'decimal', precision: 18, scale: 2 },
    { id: 'count', name: '数量', dataType: 'int64' },
  )
  await page.route('**/api/metadata/capabilities', (route) => route.fulfill({ json: { schemaMigrations: { addFields: true, addIndexes: true, storedCalculation: strategy === 'stored_sync' } } }))
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions/tags/draft', async (route) => {
    if (route.request().method() !== 'PUT') return route.fallback()
    saved = route.request().postDataJSON()
    await route.fulfill({ json: { definition: { ...record.definition, ...saved }, status: 'draft', hasCurrent: true, etag: 'saved' } })
  })
  await page.goto('/#models/tags')
  await page.getByRole('tab', { name: '属性配置' }).click()
  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await page.getByRole('button', { name: '添加属性', exact: true }).click()
    const dialog = page.getByRole('dialog', { name: '添加属性' })
    await dialog.getByRole('textbox', { name: '对象属性第4项名称' }).fill('总金额')
    const virtual = dialog.getByRole('checkbox', { name: strategy === 'virtual' ? '虚拟计算' : '计算属性' })
    await virtual.focus()
    await expect(virtual).toBeFocused()
    await page.keyboard.press('Space')
    if (strategy === 'stored_sync') {
      const select = dialog.getByRole('combobox', { name: '计算方式' })
      await select.focus()
      await page.keyboard.press('End')
      await expect(select).toHaveValue('stored_sync')
      await dialog.getByRole('spinbutton', { name: '对象属性第4项总位数' }).fill('38')
    }
    await dialog.getByRole('combobox', { name: '运算', exact: true }).selectOption('multiply')
    await dialog.getByRole('combobox', { name: '输入属性 1' }).selectOption('amount')
    await dialog.getByRole('combobox', { name: '输入属性 2' }).selectOption('count')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    if (theme === '精密白') await dialog.getByRole('button', { name: '取消' }).click()
    else await dialog.getByRole('button', { name: '添加属性', exact: true }).click()
  }
  await expect(page.getByText(strategy === 'virtual' ? '虚拟计算 · 只读' : '同步存储 · 只读')).toBeVisible()
  await page.getByRole('button', { name: '保存草稿' }).click()
  await expect.poll(() => saved?.schema?.properties.at(-1)?.calculation).toEqual({
    strategy, expression: { op: 'multiply', args: [{ fieldId: 'amount' }, { fieldId: 'count' }] },
  })
})

for (const width of [1440, 390]) test(`记录流程在 ${width}px 下可配置并随草稿保存`, async ({ page }) => {
  await page.setViewportSize({ width, height: 844 })
  const fixture = await ontologyFixture(page)
  fixture.current.find((entry) => entry.definition.id === 'normalize')!.definition.function!.input = [
    { id: 'input-title', name: '标题', dataType: 'text' },
  ]
  let saved: Definition | undefined
  await page.route('**/api/metadata/definitions/draft-only/draft', async (route) => {
    if (route.request().method() !== 'PUT') return route.fallback()
    saved = route.request().postDataJSON()
    await route.fulfill({ json: {
      definition: { ...saved, id: 'draft-only', tenantId: 'ontology-explorer-fixture', categoryId: 'knowledge', groupId: 'content', kind: 'schema' },
      status: 'draft', etag: 'saved',
    } })
  })
  await page.goto('/#models/draft-only')
  await page.getByRole('tab', { name: '记录流程' }).click()
  await page.getByRole('button', { name: '添加记录流程' }).click()
  await expect(page.getByLabel('阶段1名称')).toHaveValue('草稿')
  await page.getByRole('button', { name: '添加阶段' }).click()
  await page.getByLabel('阶段2名称').fill('审核中')
  const compute = page.getByRole('combobox', { name: '阶段2计算函数' })
  await compute.focus()
  await expect(compute).toBeFocused()
  await compute.selectOption('normalize')
  const onUpdate = page.getByLabel('在此阶段更新记录时也计算')
  await onUpdate.focus()
  await onUpdate.press('Space')
  await expect(onUpdate).toBeChecked()
  for (const name of ['建立与此记录的关系时计算', '移除与此记录的关系时计算']) {
    const control = page.getByRole('checkbox', { name })
    await control.focus()
    await control.press('Space')
    await expect(control).toBeChecked()
  }
  await expect(page.getByLabel('创建记录时也计算')).toHaveCount(0)
  const inputField = page.getByRole('combobox', { name: '参数「标题」读取字段' })
  await inputField.focus()
  await expect(inputField).toBeFocused()
  await inputField.selectOption('draft-only-title')
  await page.getByRole('combobox', { name: '阶段1计算函数' }).selectOption('normalize')
  const onCreate = page.getByLabel('创建记录时也计算')
  await onCreate.focus()
  await onCreate.press('Space')
  await page.getByRole('combobox', { name: '参数「标题」读取字段' }).first().selectOption('draft-only-title')
  const account = 'f147fbc8-ba4d-455f-a158-b68d533941a3'
  await page.getByText('阶段2通知账号', { exact: true }).click()
  await page.getByRole('button', { name: '添加通知账号' }).click()
  const recipient = page.getByLabel('阶段2通知账号1')
  await recipient.focus()
  await expect(recipient).toBeFocused()
  await recipient.fill(account)
  await page.getByRole('button', { name: '添加流转' }).click()
  await page.getByLabel('流转1名称').fill('提交审核')
  for (const [number, name] of [[2, '批准'], [3, '退回']] as const) {
    await page.getByRole('button', { name: '添加流转' }).click()
    await page.getByLabel(`流转${number}名称`).fill(name)
    await page.getByLabel(`流转${number}起点`).selectOption({ label: '审核中' })
    await page.getByLabel(`流转${number}终点`).selectOption({ label: '草稿' })
  }
  await page.getByText('阶段2审批', { exact: true }).click()
  await page.getByRole('button', { name: '配置阶段审批' }).click()
  await page.getByLabel('阶段2办理人标识').fill(account)
  await page.getByLabel('通过流转').selectOption({ label: '批准' })
  await page.getByLabel('退回流转').selectOption({ label: '退回' })
  await page.getByLabel('阶段2自动催办', { exact: true }).check()
  await page.getByLabel('阶段2首次催办等待').fill('15')
  await page.getByLabel('阶段2催办间隔').fill('10')
  await page.getByLabel('阶段2最多催办次数').fill('4')

  for (const theme of ['精密白', '深空蓝']) {
    await page.getByRole('group', { name: '界面主题' }).getByRole('button', { name: theme, exact: true }).click()
    await page.getByLabel('阶段2办理人来源').selectOption(theme === '精密白' ? 'assigneeRoleId' : 'assigneeUserGroupId')
    await page.getByLabel('阶段2办理人标识').fill(account)
    await page.getByLabel('阶段2通过方式').selectOption('all')
    const source = page.getByLabel('阶段2办理人来源')
    await source.focus()
    await expect(source).toBeFocused()
    const panel = page.getByText('阶段2审批', { exact: true }).locator('..')
    await panel.screenshot({ path: `.cache/approval-form-${width}-${theme}.png` })
    await expect(page.getByLabel('阶段2名称')).toHaveValue('审核中')
    await expect(compute).toHaveValue('normalize')
    await expect(inputField.last()).toHaveValue('draft-only-title')
    await expect(onCreate).toBeChecked()
    await expect(onUpdate.last()).toBeChecked()
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)
    expect(overflow).toBeLessThanOrEqual(1)
  }

  await page.getByLabel('阶段2办理人来源').selectOption('assignee')
  await page.getByLabel('阶段2办理人标识').fill(account)
  await page.getByLabel('阶段2通过方式').selectOption('any')

  await page.getByRole('button', { name: '保存草稿' }).click()
  await expect.poll(() => saved?.schema?.lifecycle?.stages?.length).toBe(2)
  const lifecycle = saved!.schema!.lifecycle!
  expect(lifecycle.stages[1].notifyAccountIds).toEqual([account])
  expect(lifecycle.stages[1].computeFunctionId).toBe('normalize')
  expect(lifecycle.stages[1].computeInputs).toEqual({ 'input-title': 'draft-only-title' })
  expect(lifecycle.stages[1].computeOnUpdate).toBe(true)
  expect(lifecycle.stages[1].approval).toMatchObject({ reminderAfterMinutes: 15, reminderEveryMinutes: 10, reminderLimit: 4 })
  expect(lifecycle.stages[1].computeOnLinkCreate).toBe(true)
  expect(lifecycle.stages[1].computeOnLinkDelete).toBe(true)
  expect(lifecycle.stages[0].computeOnCreate).toBe(true)
  expect(lifecycle.initialStageId).toBe(lifecycle.stages[0].id)
  expect(lifecycle.transitions).toHaveLength(3)
  expect(lifecycle.stages[1].approval).toEqual({
    assignee: account, mode: 'any', approveTransitionId: lifecycle.transitions![1].id, returnTransitionId: lifecycle.transitions![2].id,
    reminderAfterMinutes: 15, reminderEveryMinutes: 10, reminderLimit: 4,
  })
  expect(lifecycle.transitions![0]).toMatchObject({ name: '提交审核', from: lifecycle.stages[0].id, to: lifecycle.stages[1].id })
})
