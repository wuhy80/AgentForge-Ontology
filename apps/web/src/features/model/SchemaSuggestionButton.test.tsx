import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ApiError, type ApiClient } from '../../lib/api'
import { newDefinition } from './model-helpers'
import { SchemaSuggestionButton } from './SchemaSuggestionButton'

afterEach(cleanup)
const suggestion = { name: '藏书', properties: [
  { name: '书名', dataType: 'string', required: true },
  { name: '价格', dataType: 'decimal', required: false },
] }

async function generate(suggestSchema = vi.fn().mockResolvedValue(suggestion), definition = newDefinition('schema')) {
  const onApply = vi.fn()
  render(<SchemaSuggestionButton api={{ suggestSchema } as unknown as ApiClient} definition={definition} disabled={false} onApply={onApply} />)
  await userEvent.click(screen.getByRole('button', { name: 'AI 辅助建模' }))
  await userEvent.type(screen.getByLabelText('业务需求'), ' 藏书 ')
  await userEvent.click(screen.getByRole('button', { name: '生成建议' }))
  expect(suggestSchema).toHaveBeenCalledWith('藏书', expect.any(AbortSignal))
  expect(onApply).not.toHaveBeenCalled()
  return onApply
}

it('新模型只填入名称和基本属性，使用空标识与编辑器的小数默认精度', async () => {
  const apply = await generate()
  await userEvent.click(screen.getByRole('button', { name: '确认填入' }))
  expect(apply).toHaveBeenCalledWith({ name: '藏书', schema: { ...newDefinition('schema').schema, properties: [
    { id: '', name: '书名', dataType: 'string', required: true, nullable: false },
    { id: '', name: '价格', dataType: 'decimal', required: false, nullable: true, precision: 18, scale: 2 },
  ] } })
})

it('保留已编辑字段、目录与同名属性，丢弃建议中额外的绑定', async () => {
  const definition = newDefinition('schema', 'category', 'group')
  definition.name = '我的书'
  definition.description = '保留'
  const book = { id: '', name: '书名', dataType: 'text' as const }
  definition.schema!.properties = [book]
  definition.schema!.tags = ['书籍']
  const apply = await generate(vi.fn().mockResolvedValue({ ...suggestion, properties: [
    suggestion.properties[0], { ...suggestion.properties[1], id: 'foreign', mapping: { column: 'price' } },
  ] }), definition)
  expect(screen.getByText('同名，保留原属性')).toBeTruthy()
  await userEvent.click(screen.getByRole('button', { name: '确认填入' }))
  expect(apply).toHaveBeenCalledWith({ name: '我的书', schema: { ...definition.schema, properties: [
    book, { id: '', name: '价格', dataType: 'decimal', required: false, nullable: true, precision: 18, scale: 2 },
  ] } })
})

it('需求改变或重新生成失败时不能确认过期建议', async () => {
  const api = vi.fn().mockResolvedValueOnce(suggestion).mockRejectedValueOnce(new ApiError(503, 'schema_ai_unavailable', '请手动建模'))
  const apply = await generate(api)
  await userEvent.click(screen.getByRole('button', { name: '重新生成' }))
  expect(screen.getByRole('alert').textContent).toBe('请手动建模')
  expect(screen.queryByRole('button', { name: '确认填入' })).toBeNull()
  await userEvent.clear(screen.getByLabelText('业务需求'))
  expect(screen.queryByRole('alert')).toBeNull()
  expect(apply).not.toHaveBeenCalled()
})

it('拒绝重复属性和缺失必填标志的响应', async () => {
  const api = vi.fn().mockResolvedValueOnce({ ...suggestion, properties: [suggestion.properties[0], suggestion.properties[0]] })
    .mockResolvedValueOnce({ ...suggestion, properties: [{ name: '价格', dataType: 'decimal' }] })
  await generate(api)
  expect(screen.getByRole('alert')).toBeTruthy()
  await userEvent.click(screen.getByRole('button', { name: '生成建议' }))
  expect(screen.getByRole('alert')).toBeTruthy()
  expect(screen.queryByRole('button', { name: '确认填入' })).toBeNull()
})

it('关闭弹窗取消正在生成的请求', async () => {
  const api = vi.fn().mockReturnValue(new Promise(() => {}))
  const apply = await generate(api)
  await userEvent.click(screen.getByRole('button', { name: '取消' }))
  expect(api.mock.calls[0][1].aborted).toBe(true)
  expect(apply).not.toHaveBeenCalled()
})
