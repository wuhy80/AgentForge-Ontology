import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { useState } from 'react'
import type { ApiClient } from '../../lib/api'
import type { DefinitionRecord, Link } from '../../lib/types'
import { ModelEditor } from './ModelEditor'
import { LinkStorageEditor, validateLinkStorage } from './LinkStorageEditor'

afterEach(cleanup)
function schema(id: string, dataSourceId?: string): DefinitionRecord {
  return { status: 'active', etag: id, definition: { id, tenantId: 'tenant', categoryId: 'category', groupId: 'group', kind: 'schema', name: id === 'notes' ? '笔记' : '标签', schema: {
    mode: dataSourceId ? 'db_2_schema' : 'schema_2_db', storageLayout: 'single', properties: [{ id: 'name', name: '名称', dataType: 'string' }], ...(dataSourceId ? { storageBinding: { dataSourceId, namespace: 'public', table: id, idColumn: 'id' } } : {}),
  } } }
}
const link: Link = { sourceSchemaId: 'notes', targetSchemaId: 'tags', forwardName: '标记标签', reverseName: '标记笔记', cardinality: 'N:M', onDelete: 'restrict' }
const schemas = [schema('notes'), schema('tags')]

it('SQLite 外键拒绝跨文件和关联表，仅开启对象写入时禁用关系映射', async () => {
  const dataSourceId = 'sqlite:notes'
  const endpoints = [schema('notes', dataSourceId), schema('tags', dataSourceId)]
  const fk: Link = { ...link, cardinality: 'N:1', storageBinding: { mode: 'foreign_key', dataSourceId, foreignKeySide: 'source', foreignKeyColumn: 'tag' } }
  expect(validateLinkStorage(fk, endpoints)).toBeUndefined()
  expect(validateLinkStorage({ ...fk, cardinality: '1:1' }, endpoints)).toContain('一对多')
  expect(validateLinkStorage(fk, [endpoints[0], schema('tags', 'sqlite:other')])).toContain('SQLite')
  expect(validateLinkStorage({ ...fk, storageBinding: { mode: 'junction', dataSourceId } }, endpoints)).toContain('SQLite')
  const api = { listDataSources: vi.fn().mockResolvedValue([{ id: dataSourceId, driver: 'sqlite', sqliteWritable: true }]) } as unknown as ApiClient
  render(<LinkStorageEditor api={api} schemas={endpoints} locked={false} active link={link} onChange={vi.fn()} />)
  await screen.findByText('允许写入的 SQLite 来源需另行开启 allowLinkWrites 才能映射关系。')
  expect(screen.getByRole('option', { name: '映射对象表中的外键（来源未开启关系写入）' })).toBeTruthy()
  for (const option of screen.getByLabelText('关系存储方式').querySelectorAll('option')) {
    expect(option.disabled).toBe(!!option.value)
  }
})

it('SQLite 关系写入仅说明来源配置，提示初始化与操作授权要求', async () => {
  const id = 'sqlite:notes'
  const api = { listDataSources: vi.fn().mockResolvedValue([{ id, driver: 'sqlite', sqliteWritable: true, sqliteLinkWrites: true }]) }
  const onChange = vi.fn()
  render(<LinkStorageEditor api={api as unknown as ApiClient} schemas={[schema('notes', id), schema('tags', id)]}
    locked={false} active link={{ ...link, cardinality: 'N:1' }} onChange={onChange} />)
  const option = await screen.findByRole('option', { name: '映射对象表中的外键（来源已开启关系写入）' })
  expect(option.matches(':disabled')).toBe(false)
  expect(screen.getByText('将多端的整数外键映射为可写属性。两端完成写入初始化且用户获得相应权限后，创建记录时可关联已有对象，编辑时可改绑。可空外键可清空，删除前须解除所有关联。')).toBeTruthy()
  fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: 'foreign_key' } })
  expect(onChange.mock.lastCall?.[0].storageBinding).toEqual({ mode: 'foreign_key', dataSourceId: id, foreignKeySide: 'source', foreignKeyColumn: '' })
})

it('SQLite 来源不可见时不借用其他来源的写入配置或推断只读', async () => {
  const api = { listDataSources: vi.fn().mockResolvedValue([{ id: 'sqlite:other', driver: 'sqlite', sqliteWritable: true, sqliteLinkWrites: true }]) }
  function editor(id: string) {
    const fk: Link = { ...link, cardinality: 'N:1', storageBinding: { mode: 'foreign_key', dataSourceId: id, foreignKeySide: 'source', foreignKeyColumn: 'tag_id' } }
    return <LinkStorageEditor api={api as unknown as ApiClient} schemas={[schema('notes', id), schema('tags', id)]}
      locked active link={fk} onChange={vi.fn()} />
  }
  const view = render(editor('sqlite:other'))
  await screen.findByRole('option', { name: '映射对象表中的外键（来源已开启关系写入）', selected: true })
  view.rerender(editor('sqlite:notes'))
  expect(screen.getByRole('option', { name: '映射对象表中的外键', selected: true })).toBeTruthy()
  expect(screen.getByText('SQLite 仅支持同一来源的整数外键映射，关系基数须为一对多或多对一。')).toBeTruthy()
  expect(screen.queryByText(/只读 SQLite 来源|可写属性/)).toBeNull()
})

it('组合归属限制基数与其他模式，发布后锁定', () => {
  const managed: Link = { ...link, composition: true, cardinality: '1:N', storageBinding: { mode: 'managed' } }
  expect(validateLinkStorage(managed, schemas)).toBeUndefined()
  for (const patch of [{ cardinality: 'N:1' }, { temporal: true }, { ordered: true }, { topology: 'tree' }, { storageBinding: undefined }] as Partial<Link>[]) {
    expect(validateLinkStorage({ ...managed, ...patch }, schemas)).toContain('组合归属')
  }
  const view = render(<LinkStorageEditor api={{} as ApiClient} schemas={schemas} locked={false} active link={managed} onChange={vi.fn()} />)
  expect((screen.getByLabelText('记录关系有效时间') as HTMLInputElement).disabled).toBe(true)
  expect((screen.getByLabelText('按来源对象维护成员顺序') as HTMLInputElement).disabled).toBe(true)
  fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: '' } })
  expect(screen.getByText('请先关闭组合归属，再切换存储方式。')).toBeTruthy()
  view.rerender(<LinkStorageEditor api={{} as ApiClient} schemas={schemas} locked active link={managed} onChange={vi.fn()} />)
  const control = screen.getByLabelText(/组合归属（来源/) as HTMLInputElement
  expect(control.checked && control.disabled).toBe(true)
})

it('强制归属只接受合法托管组合，不能以普通编辑解除生效声明', () => {
  const managed: Link = { ...link, composition: true, requiredOwner: true, cardinality: '1:N', storageBinding: { mode: 'managed' } }
  expect(validateLinkStorage(managed, schemas)).toBeUndefined()
  expect(validateLinkStorage({ ...managed, cardinality: '1:1' }, schemas)).toBeUndefined()
  expect(validateLinkStorage({ ...managed, requiredOwner: false }, schemas, true)).toContain('不能通过编辑关闭')
  for (const patch of [{ composition: undefined }, { composition: false }, { storageBinding: { mode: 'junction' } },
    { temporal: true }, { topology: 'dag' }, { ordered: true }, { contextSchemaId: 'notes' },
    { cardinality: 'N:1' }, { onDelete: 'cascade' }] as Partial<Link>[]) {
    expect(validateLinkStorage({ ...managed, ...patch }, schemas)).toContain('组合归属')
  }
  expect(validateLinkStorage(managed, [schema('notes', 'external'), schemas[1]])).toContain('平台默认存储')
})

it('级联删除仅可在新建托管组合设置，与强制归属兼容，保持限制删除', () => {
  const managed: Link = { ...link, composition: true, requiredOwner: true, cardinality: '1:N', storageBinding: { mode: 'managed' } }
  const cascade = { ...managed, cascadeDeleteParts: true }
  expect(validateLinkStorage(cascade, schemas)).toBeUndefined()
  for (const patch of [{ composition: false }, { storageBinding: undefined }, { temporal: true }, { onDelete: 'cascade' }, { cardinality: 'N:M' }]) {
    expect(validateLinkStorage({ ...cascade, ...patch } as Link, schemas)).toBeTruthy()
  }
  expect(validateLinkStorage(cascade, schemas, false, false)).toContain('发布后不能更改')
  expect(validateLinkStorage(managed, schemas, true, true)).toContain('发布后不能更改')
  const onChange = vi.fn()
  const editor = (value: Link, locked: boolean) => <LinkStorageEditor api={{} as ApiClient} schemas={schemas} active
    locked={locked} link={value} onChange={onChange} />
  const view = render(editor(managed, false))
  const control = () => screen.getByLabelText('允许级联删除部件') as HTMLInputElement
  expect(control().checked).toBe(false)
  fireEvent.click(control())
  expect(onChange).toHaveBeenCalledWith(cascade)
  view.rerender(editor(cascade, false))
  expect(screen.getByLabelText(/组合归属（来源/).matches(':disabled')).toBe(true)
  fireEvent.click(control())
  expect(onChange.mock.lastCall?.[0].cascadeDeleteParts).toBeUndefined()
  for (const value of [managed, cascade]) {
    view.rerender(editor(value, true))
    expect(control().disabled).toBe(true)
    expect(control().checked).toBe(!!value.cascadeDeleteParts)
  }
})

it('时间型只在新建普通托管关系配置，与成员顺序互斥并在发布后锁定', () => {
  function Harness({ locked = false }: { locked?: boolean }) {
    const [value, setValue] = useState<Link>({ ...link, temporal: locked, storageBinding: { mode: 'managed' } })
    return <LinkStorageEditor api={{} as ApiClient} schemas={schemas} locked={locked} active link={value} onChange={setValue} />
  }
  const view = render(<Harness />)
  fireEvent.click(screen.getByLabelText('记录关系有效时间'))
  expect((screen.getByLabelText('按来源对象维护成员顺序') as HTMLInputElement).disabled).toBe(true)
  fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: 'junction' } })
  expect(screen.getByText('请先关闭关系有效时间，再切换存储方式。')).toBeTruthy()
  view.unmount()
  render(<Harness locked />)
  expect((screen.getByLabelText('记录关系有效时间') as HTMLInputElement).disabled).toBe(true)
  expect(validateLinkStorage({ ...link, temporal: true, ordered: true, storageBinding: { mode: 'managed' } }, schemas)).toContain('有效时间')
})

describe('Link物理映射', () => {
  it('已生效的纯定义允许补充映射，草稿仍可更改，发布后锁定', async () => {
    const initialRecord: DefinitionRecord = { status: 'active', etag: 'current', definition: { ...schemas[0].definition, id: 'note-tags', kind: 'link', name: '笔记标记标签', schema: undefined, link } }
    const api = {
      listGroups: vi.fn().mockResolvedValue([{ id: 'group', categoryId: 'category', tenantId: 'tenant', name: '基础资料' }]),
      saveDraft: vi.fn().mockImplementation(async (_id, definition) => ({ definition, status: 'draft', etag: 'draft-current' })),
      publish: vi.fn().mockResolvedValue({ id: 'publication', tenantId: 'tenant', definitionId: 'note-tags', status: 'succeeded' }),
    }
    render(<ModelEditor api={api as unknown as ApiClient} categoryId="category" categories={[{ id: 'category', tenantId: 'tenant', name: '知识库' }]} entries={[...schemas, initialRecord]} currentEntries={[...schemas, initialRecord]} initialKind="link" initialRecord={initialRecord} onClose={vi.fn()} onOrganizations={vi.fn()} onSaved={vi.fn().mockResolvedValue(undefined)} onPending={vi.fn()} onPublished={vi.fn().mockResolvedValue(undefined)} />)
    expect((await screen.findByLabelText('来源模型') as HTMLSelectElement).disabled).toBe(true)
    fireEvent.click(screen.getByRole('tab', { name: '数据映射' }))
    expect(screen.getByText(/当前只有关系定义/)).toBeTruthy()
    fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: 'managed' } })
    fireEvent.click(screen.getByRole('button', { name: '保存草稿' }))
    await waitFor(() => expect(api.saveDraft).toHaveBeenCalled())
    expect(api.saveDraft.mock.calls[0][1].link.storageBinding).toEqual({ mode: 'managed' })
    expect((screen.getByLabelText('关系存储方式') as HTMLSelectElement).disabled).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: '发布定义' }))
    await screen.findByText('发布成功，当前定义已生效。')
    expect((screen.getByLabelText('关系存储方式') as HTMLSelectElement).disabled).toBe(true)
  })

  it('外部关联表从真实目录选表列并继承两端数据源', async () => {
    const api = {
      listDataSources: vi.fn().mockResolvedValue([{ id: 'source', name: '知识库数据库', driver: 'postgresql', enabled: true }]),
      listSourceTables: vi.fn().mockResolvedValue([{ namespace: 'public', name: 'note_tags', type: 'table' }]),
      inspectSourceTable: vi.fn().mockResolvedValue({ columns: ['note_id', 'tag_id', 'tenant_id'].map((name) => ({ name, databaseType: 'text' })) }),
    }
    function Editor() {
      const [value, setValue] = useState(link)
      return <><LinkStorageEditor api={api as unknown as ApiClient} link={value} schemas={[schema('notes', 'source'), schema('tags', 'source')]} locked={false} active onChange={setValue} /><output aria-label="配置结果">{JSON.stringify(value.storageBinding)}</output></>
    }
    render(<Editor />)
    fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: 'junction' } })
    await screen.findByRole('option', { name: 'public.note_tags' })
    fireEvent.change(screen.getByLabelText('关联表'), { target: { value: JSON.stringify(['public', 'note_tags']) } })
    await waitFor(() => expect(api.inspectSourceTable).toHaveBeenCalled())
    await screen.findAllByRole('option', { name: 'note_id · text' })
    fireEvent.change(screen.getByLabelText('来源对象关联列'), { target: { value: 'note_id' } })
    fireEvent.change(screen.getByLabelText('目标对象关联列'), { target: { value: 'tag_id' } })
    fireEvent.change(screen.getByLabelText('关联表租户列'), { target: { value: 'tenant_id' } })
    expect(JSON.parse(screen.getByLabelText('配置结果').textContent!)).toEqual({ mode: 'junction', dataSourceId: 'source', namespace: 'public', table: 'note_tags', sourceColumn: 'note_id', targetColumn: 'tag_id', tenantColumn: 'tenant_id' })
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('要求跨源关联表位于端点来源，并校验平台映射和外键基数', () => {
    expect(validateLinkStorage({ ...link, storageBinding: { mode: 'managed' } }, [schema('notes', 'source'), schema('tags')])).toContain('平台默认存储')
    expect(validateLinkStorage({ ...link, storageBinding: { mode: 'junction', dataSourceId: 'source', table: 'edges', sourceColumn: 'a', targetColumn: 'b' } }, [schema('notes', 'source'), schema('tags', 'other')])).toBeUndefined()
    expect(validateLinkStorage({ ...link, storageBinding: { mode: 'junction', dataSourceId: 'third', table: 'edges', sourceColumn: 'a', targetColumn: 'b' } }, [schema('notes', 'source'), schema('tags', 'other')])).toContain('任一端')
    expect(validateLinkStorage({ ...link, storageBinding: { mode: 'foreign_key', dataSourceId: 'source', foreignKeySide: 'source', foreignKeyColumn: 'tag_id' } }, [schema('notes', 'source'), schema('tags', 'source')])).toContain('基数不匹配')
    expect(validateLinkStorage({ ...link, cardinality: 'N:1', storageBinding: { mode: 'foreign_key', dataSourceId: 'source', foreignKeySide: 'source', foreignKeyColumn: 'tag_id' } }, [schema('notes', 'source'), schema('tags', 'source')])).toBeUndefined()
  })
})

it('关系属性校验名称、保持标识并防止切换映射丢失配置', () => {
  function Harness() {
    const [value, setValue] = useState<Link>({ ...link, storageBinding: { mode: 'managed' } })
    return <LinkStorageEditor api={{} as ApiClient} schemas={schemas} locked={false} active link={value} onChange={setValue} />
  }
  render(<Harness />)
  fireEvent.click(screen.getByText('添加关系属性'))
  expect(screen.getByText('请填写不重复的关系属性名称。')).toBeTruthy()
  const name = screen.getByLabelText('关系属性1名称')
  fireEvent.change(name, { target: { value: '数量' } })
  fireEvent.change(screen.getByLabelText('关系属性1类型'), { target: { value: 'int64' } })
  expect(screen.getByLabelText('关系属性1名称')).toBe(name)
  fireEvent.change(screen.getByLabelText('关系存储方式'), { target: { value: 'junction' } })
  expect(screen.getByText('请先移除关系属性并关闭有序成员，再切换存储方式。')).toBeTruthy()
  fireEvent.click(screen.getByText('添加关系属性'))
  fireEvent.change(screen.getByLabelText('关系属性2名称'), { target: { value: ' 数量 ' } })
  expect(screen.getByText('请填写不重复的关系属性名称。')).toBeTruthy()
  fireEvent.click(screen.getByLabelText('移除关系属性2'))
  expect(screen.queryByText('请填写不重复的关系属性名称。')).toBeNull()
})
