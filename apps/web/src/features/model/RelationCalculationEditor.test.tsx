import { useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ApiClient } from '../../lib/api'
import type { Property } from '../../lib/types'
import { RelationCalculationEditor } from './RelationCalculationEditor'
import type { RelationCalculation } from './relation-calculation'

afterEach(cleanup)
const fields: Property[] = [
  { id: 'amount', name: '金额', dataType: 'decimal', precision: 21, scale: 3 },
  { id: 'state', name: '状态', dataType: 'string', enumId: 'enum', enumValues: [{ code: 'old', label: '历史', deprecated: true }] },
  { id: 'old', name: '旧字段', dataType: 'string', deprecated: true },
  { id: 'file', name: '附件', dataType: 'string', fileKind: 'attachment' },
]
function fixture() {
  const api = { schemaLinks: vi.fn().mockResolvedValue([
    { linkRef: { id: 'link' }, direction: 'out', name: '明细', targetSchemaId: 'other', hasStorageBinding: true, storageMode: 'managed' },
    { linkRef: { id: 'context' }, direction: 'out', name: '上下文关系', targetSchemaId: 'other', contextSchemaId: 'context', hasStorageBinding: true, storageMode: 'managed' },
  ]), getCurrent: vi.fn().mockResolvedValue({ definition: { schema: { properties: fields } } }) }
  const onChange = vi.fn(), onValidationChange = vi.fn()
  return { api, onChange, onValidationChange }
}
function Harness({ api, initial, onChange, onValidationChange, locked = false, allowInputChange = false, allowPath = true }: { api: ApiClient; initial: RelationCalculation; onChange: (value: RelationCalculation) => void; onValidationChange: (error: string | undefined) => void; locked?: boolean; allowInputChange?: boolean; allowPath?: boolean }) {
  const [value, setValue] = useState(initial)
  return <RelationCalculationEditor api={api} schemaId="root" calculation={value} locked={locked} allowPath={allowPath} allowInputChange={allowInputChange} onValidationChange={onValidationChange} onChange={next => { setValue(next); onChange(next) }} />
}
const initial: RelationCalculation = { strategy: 'virtual', expression: { op: 'count', args: [], relation: { linkId: 'link', direction: 'out', neighborSchemaId: 'other' } } }

describe('跨关系汇总属性编辑', () => {
  it('服务未声明多跳时保留单跳入口', async () => {
    const f = fixture(); render(<Harness {...f} api={f.api as unknown as ApiClient} initial={initial} allowPath={false} />)
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    expect(screen.queryByRole('button', { name: '添加下一层关系' })).toBeNull()
    expect((screen.getByLabelText('汇总关系') as HTMLSelectElement).disabled).toBe(false)
  })
  it('服务未声明多跳时已保存的路径只读展示', async () => {
    const f = fixture()
    const value: RelationCalculation = { strategy: 'virtual', expression: { op: 'count', args: [], relation: { path: [
      { linkId: 'link', direction: 'out', neighborSchemaId: 'other' }, { linkId: 'link', direction: 'in', neighborSchemaId: 'other' },
    ] } } }
    render(<Harness {...f} api={f.api as unknown as ApiClient} initial={value} allowPath={false} allowInputChange />)
    await screen.findByText('当前服务未声明多跳汇总能力，此路径仅供查看。')
    for (const label of ['第1层关系', '第2层关系', '汇总运算']) expect((screen.getByLabelText(label) as HTMLSelectElement).disabled).toBe(true)
    expect(screen.queryByRole('button', { name: '添加下一层关系' })).toBeNull()
    expect(f.onChange).not.toHaveBeenCalled()
  })
  it('配置平均、最大、最小与精确条件，切回计数清除数值输入', async () => {
    const f = fixture(); render(<Harness {...f} api={f.api as unknown as ApiClient} initial={initial} />)
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    expect(screen.queryByRole('option', { name: /上下文关系/ })).toBeNull()
    await userEvent.selectOptions(screen.getByLabelText('汇总运算'), 'avg')
    await userEvent.selectOptions(screen.getByLabelText('对端数值属性'), 'amount')
    await userEvent.click(screen.getByLabelText('筛选对端记录'))
    await userEvent.selectOptions(screen.getByLabelText('汇总运算符'), 'gt')
    await userEvent.type(screen.getByLabelText('汇总比较值'), '9007199254740993.001')
    for (const op of ['min', 'max', 'avg']) {
      await userEvent.selectOptions(screen.getByLabelText('汇总运算'), op)
      expect((screen.getByLabelText('对端数值属性') as HTMLSelectElement).value).toBe('amount')
    }
    expect(f.onChange.mock.lastCall?.[0].expression).toMatchObject({ op: 'avg', relation: { fieldId: 'amount', where: { op: 'gt', field: 'amount', value: '9007199254740993.001' } } })
    await userEvent.selectOptions(screen.getByLabelText('汇总运算'), 'count')
    expect(f.onChange.mock.lastCall?.[0].expression.relation.fieldId).toBeUndefined()
    expect(screen.queryByLabelText('对端数值属性')).toBeNull()
    expect(screen.getByText(/没有有效数值时为空/)).toBeTruthy()
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
  })
  it('条件值类型与目录变化立即报告，历史枚举值仍可选择', async () => {
    const f = fixture(); render(<Harness {...f} api={f.api as unknown as ApiClient} initial={initial} />)
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    await userEvent.click(screen.getByLabelText('筛选对端记录'))
    expect(await screen.findByRole('alert')).toBeTruthy()
    await userEvent.type(screen.getByLabelText('汇总比较值'), '1.0001')
    expect(screen.getByRole('alert').textContent).toContain('精度')
    expect(screen.queryByRole('option', { name: '旧字段' })).toBeNull()
    expect(screen.queryByRole('option', { name: '附件' })).toBeNull()
    await userEvent.selectOptions(screen.getByLabelText('汇总字段'), 'state')
    await userEvent.selectOptions(screen.getByLabelText('汇总比较值'), 'old')
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    expect(f.onChange.mock.lastCall?.[0].expression.relation.where.value).toBe('old')
  })
  it('已发布定义的关系、数值输入和条件保持锁定；目录失败保留原配置', async () => {
    const f = fixture()
    f.api.getCurrent.mockRejectedValue(new Error('无法读取对端属性'))
    const value: RelationCalculation = { strategy: 'virtual', expression: { op: 'sum', args: [], relation: { linkId: 'link', direction: 'out', neighborSchemaId: 'other', fieldId: 'amount', where: { op: 'isNull', field: 'state' } } } }
    render(<Harness {...f} api={f.api as unknown as ApiClient} initial={value} locked />)
    expect((await screen.findByRole('alert')).textContent).toContain('无法读取对端属性')
    for (const label of ['汇总关系', '汇总运算', '对端数值属性', '汇总字段', '汇总运算符']) expect((screen.getByLabelText(label) as HTMLSelectElement).disabled).toBe(true)
    expect(f.onChange).not.toHaveBeenCalled()
  })
  it('允许虚拟输入切换时可修改条件，保持已发布运算和关系锁定', async () => {
    const f = fixture()
    const value: RelationCalculation = { strategy: 'virtual', expression: { op: 'sum', args: [], relation: { linkId: 'link', direction: 'out', neighborSchemaId: 'other', fieldId: 'amount' } } }
    render(<Harness {...f} api={f.api as unknown as ApiClient} initial={value} locked allowInputChange />)
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    for (const label of ['汇总关系', '汇总运算']) expect((screen.getByLabelText(label) as HTMLSelectElement).disabled).toBe(true)
    expect((screen.getByLabelText('对端数值属性') as HTMLSelectElement).disabled).toBe(false)
    await userEvent.click(screen.getByLabelText('筛选对端记录'))
    await userEvent.selectOptions(screen.getByLabelText('汇总运算符'), 'isNotNull')
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    expect(f.onChange.mock.lastCall?.[0].expression.relation.where).toEqual({ op: 'isNotNull', field: 'amount' })
  })
  it('逐层读取关系目录，四跳保存完整路径，修改中间关系清除后续和数值输入', async () => {
    const f = fixture()
    f.api.schemaLinks.mockImplementation(async () => [
      { linkRef: { id: 'link' }, direction: 'out', name: '明细', targetSchemaId: 'other', hasStorageBinding: true, storageMode: 'managed' },
      { linkRef: { id: 'alternate' }, direction: 'in', name: '另一关系', targetSchemaId: 'alternate-model', hasStorageBinding: true, storageMode: 'managed' },
    ])
    render(<Harness {...f} api={f.api as unknown as ApiClient} initial={{ ...initial, expression: { ...initial.expression, op: 'avg', relation: { ...initial.expression.relation, fieldId: 'amount' } } }} />)
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    await userEvent.click(screen.getByLabelText('筛选对端记录'))
    await userEvent.selectOptions(screen.getByLabelText('汇总运算符'), 'isNotNull')
    for (let length = 2; length <= 4; length++) {
      await userEvent.click(screen.getByRole('button', { name: '添加下一层关系' }))
      expect(f.onChange.mock.lastCall?.[0].expression.relation.fieldId).toBeUndefined()
      await userEvent.selectOptions(screen.getByLabelText(`第${length}层关系`), 'link:out')
      await waitFor(() => expect(f.api.getCurrent).toHaveBeenCalledTimes(length))
      if (length < 4) await waitFor(() => expect((screen.getByRole('button', { name: '添加下一层关系' }) as HTMLButtonElement).disabled).toBe(false))
    }
    expect((screen.getByRole('button', { name: '添加下一层关系' }) as HTMLButtonElement).disabled).toBe(true)
    expect(f.api.schemaLinks.mock.calls.map(call => call[0])).toEqual(['root', 'other', 'other', 'other'])
    await userEvent.selectOptions(screen.getByLabelText('对端数值属性'), 'amount')
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    const relation = f.onChange.mock.lastCall?.[0].expression.relation
    expect(relation.path).toHaveLength(4)
    expect(relation.path[0].where).toEqual({ op: 'isNotNull', field: 'amount' })
    expect(relation).not.toHaveProperty('linkId')
    await userEvent.selectOptions(screen.getByLabelText('第2层关系'), 'alternate:in')
    expect(f.onChange.mock.lastCall?.[0].expression.relation.path).toHaveLength(2)
    expect(f.onChange.mock.lastCall?.[0].expression.relation.fieldId).toBeUndefined()
    expect(screen.queryByLabelText('第3层关系')).toBeNull()
    await userEvent.click(screen.getByRole('button', { name: '移除此层及后续' }))
    expect(f.onChange.mock.lastCall?.[0].expression.relation).toEqual({ linkId: 'link', direction: 'out', neighborSchemaId: 'other', where: { op: 'isNotNull', field: 'amount' } })
    expect(screen.getByLabelText('汇总关系')).toBeTruthy()
  })
  it('已发布路径允许条件输入切换，保留原路径且不能增删层级', async () => {
    const f = fixture()
    const value: RelationCalculation = { strategy: 'virtual', expression: { op: 'sum', args: [], relation: { path: [
      { linkId: 'link', direction: 'out', neighborSchemaId: 'other' },
      { linkId: 'link', direction: 'out', neighborSchemaId: 'other' },
    ], fieldId: 'amount' } } }
    render(<Harness {...f} api={f.api as unknown as ApiClient} initial={value} locked allowInputChange />)
    await waitFor(() => expect(f.onValidationChange).toHaveBeenLastCalledWith(undefined))
    for (const label of ['第1层关系', '第2层关系']) expect((screen.getByLabelText(label) as HTMLSelectElement).disabled).toBe(true)
    expect(screen.queryByRole('button', { name: '添加下一层关系' })).toBeNull()
    expect(screen.queryByRole('button', { name: '移除此层及后续' })).toBeNull()
    await userEvent.click(screen.getByLabelText('第1层筛选对端记录'))
    await userEvent.selectOptions(screen.getByLabelText('第1层汇总运算符'), 'isNotNull')
    expect(f.onChange.mock.lastCall?.[0].expression.relation.path[0].where).toEqual({ op: 'isNotNull', field: 'amount' })
    expect(f.onChange.mock.lastCall?.[0].expression.relation.path[1]).toEqual(value.expression.relation!.path![1])
  })
})
