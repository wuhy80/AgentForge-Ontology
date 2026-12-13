import { describe, expect, it, vi } from 'vitest'
import { useState } from 'react'
import { fireEvent, render, screen } from '@testing-library/react'
import { Dialog } from './Dialog'

describe('Dialog keyboard and focus', () => {
  it('Escape closes only the nested dialog', () => {
    const outer = vi.fn(), inner = vi.fn()
    function Harness() {
      const [opened, setOpened] = useState(false)
      return <Dialog title="记录" onClose={outer}><button onClick={() => setOpened(true)}>打开转派</button>{opened && <Dialog title="转派" onClose={() => { inner(); setOpened(false) }}><input aria-label="办理人" /></Dialog>}</Dialog>
    }
    const view = render(<Harness />)
    fireEvent.click(screen.getByText('打开转派'))
    fireEvent.keyDown(screen.getByLabelText('办理人'), { key: 'Escape' })
    expect(inner).toHaveBeenCalledOnce(); expect(outer).not.toHaveBeenCalled()
    expect(screen.getByRole('dialog', { name: '记录' })).toBeTruthy()
    view.unmount()
  })

  it('keeps keyboard focus inside the dialog and restores the opener on close', () => {
    const opener = document.createElement('button')
    opener.textContent = '打开编辑器'; document.body.append(opener); opener.focus()
    const close = vi.fn()
    const view = render(<Dialog title="新建对象" onClose={close}><label>名称<input /></label><button type="button">保存</button></Dialog>)
    const input = screen.getByLabelText('名称')
    expect(document.activeElement).toBe(input)
    const last = screen.getByRole('button', { name: '保存' })
    last.focus(); fireEvent.keyDown(last, { key: 'Tab' })
    expect(document.activeElement).toBe(screen.getByRole('button', { name: '关闭对话框' }))
    fireEvent.keyDown(document.activeElement!, { key: 'Tab', shiftKey: true })
    expect(document.activeElement).toBe(last)
    fireEvent.keyDown(last, { key: 'Escape' }); expect(close).toHaveBeenCalledOnce()
    view.unmount(); expect(document.activeElement).toBe(opener)
    opener.remove()
  })
})
