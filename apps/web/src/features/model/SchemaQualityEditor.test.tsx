import { useState } from 'react'
import { afterEach, expect, it } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { Schema } from '../../lib/types'
import { SchemaQualityEditor } from './SchemaQualityEditor'

afterEach(cleanup)
const schema: Schema = { mode: 'schema_2_db', storageLayout: 'single', properties: [
  { id: 'amount', name: '金额', dataType: 'decimal', precision: 24, scale: 3 },
  { id: 'code', name: '业务编码', dataType: 'string' },
] }
function Editor() {
  const [value, setValue] = useState(schema)
  return <><SchemaQualityEditor schema={value} available disabled={false} onChange={setValue} /><output aria-label="规则配置">{JSON.stringify(value.qualityRules)}</output></>
}
it('配置条件与写入校验，切换为重复规则时清除条件和强制开关', async () => {
  render(<Editor />)
  await userEvent.click(screen.getByRole('button', { name: '添加质量规则' }))
  await userEvent.type(screen.getByLabelText('质量规则1比较值'), '9007199254740993.001')
  await userEvent.click(screen.getByLabelText('质量规则1写入校验'))
  expect(screen.getByLabelText('规则配置').textContent).toContain('"enforce":true')
  await userEvent.selectOptions(screen.getByLabelText('质量规则1类型'), 'duplicate')
  await userEvent.click(screen.getByLabelText('质量规则1重复键：业务编码'))
  const value = JSON.parse(screen.getByLabelText('规则配置').textContent!)[0]
  expect(value).toMatchObject({ kind: 'duplicate', fieldIds: ['amount', 'code'] })
  expect(value.condition).toBeUndefined(); expect(value.enforce).toBeUndefined()
  await userEvent.click(screen.getByRole('button', { name: '删除质量规则1' }))
  expect(screen.getByText('尚未配置数据质量规则。')).toBeTruthy()
})
it('旧服务保留已有规则但不能编辑', () => {
  render(<SchemaQualityEditor schema={schema} available={false} disabled={false} onChange={() => { throw new Error('不应修改') }} />)
  expect((screen.getByRole('button', { name: '添加质量规则' }) as HTMLButtonElement).disabled).toBe(true)
})
