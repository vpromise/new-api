/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'

import {
  PromptInput,
  PromptInputProvider,
  PromptInputTextarea,
} from '../prompt-input'

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function setupFiles() {
  const revoke = vi.fn()
  vi.stubGlobal(
    'URL',
    Object.assign(class extends URL {}, {
      createObjectURL: (file: File) => `blob:${file.name}`,
      revokeObjectURL: revoke,
    })
  )
  const load = vi.fn(async () => ({
    ok: true,
    blob: async () => new Blob(['file'], { type: 'text/plain' }),
  }))
  vi.stubGlobal('fetch', load)
  return { load, revoke }
}

test('an unreadable attachment preserves the draft and can be retried', async () => {
  const user = userEvent.setup()
  const { load, revoke } = setupFiles()
  load.mockRejectedValueOnce(new Error('fixture failure'))
  const submit = vi.fn()
  const error = vi.fn()
  render(
    <PromptInput onSubmit={submit} onError={error}>
      <PromptInputTextarea />
      <button type='submit'>Send</button>
    </PromptInput>
  )
  const input = screen.getByRole('textbox')
  await user.type(input, 'draft')
  await user.upload(
    screen.getByLabelText('Upload files'),
    new File(['file'], 'a.txt', { type: 'text/plain' })
  )
  const send = screen.getByRole('button', { name: 'Send' })
  await user.click(send)
  await waitFor(() =>
    expect(error).toHaveBeenCalledWith(
      expect.objectContaining({ code: 'file_read' })
    )
  )
  expect(input).toHaveValue('draft')
  expect(submit).not.toHaveBeenCalled()
  expect(revoke).not.toHaveBeenCalled()
  await user.click(send)
  await waitFor(() =>
    expect(submit).toHaveBeenCalledWith(
      {
        text: 'draft',
        files: [
          expect.objectContaining({
            filename: 'a.txt',
            url: expect.stringMatching(/^data:text\/plain;base64,/),
          }),
        ],
      },
      expect.anything()
    )
  )
  expect(input).toHaveValue('')
  expect(revoke).toHaveBeenCalledWith('blob:a.txt')
})

test('adding a second file keeps the first usable until unmount', async () => {
  const user = userEvent.setup()
  const { revoke } = setupFiles()
  const view = render(<PromptInput onSubmit={vi.fn()} />)
  const picker = screen.getByLabelText('Upload files')
  await user.upload(picker, new File(['1'], 'a'))
  await user.upload(picker, new File(['2'], 'b'))
  expect(revoke).not.toHaveBeenCalled()
  view.unmount()
  expect(revoke).toHaveBeenCalledWith('blob:a')
  expect(revoke).toHaveBeenCalledWith('blob:b')
})

test('a pending submission cannot clear a newer provider draft or new attachments', async () => {
  const user = userEvent.setup()
  const { revoke } = setupFiles()
  let finish!: () => void
  const pending = new Promise<void>((resolve) => {
    finish = resolve
  })
  const submit = vi.fn(() => pending)
  render(
    <PromptInputProvider initialInput='old'>
      <PromptInput onSubmit={submit}>
        <PromptInputTextarea />
        <button type='submit'>Send</button>
      </PromptInput>
    </PromptInputProvider>
  )
  const picker = screen.getByLabelText('Upload files')
  await user.upload(picker, new File(['1'], 'a'))
  await user.click(screen.getByRole('button', { name: 'Send' }))
  await waitFor(() => expect(submit).toHaveBeenCalledOnce())
  await user.click(screen.getByRole('button', { name: 'Send' }))
  expect(submit).toHaveBeenCalledOnce()
  const input = screen.getByRole('textbox')
  fireEvent.change(input, { target: { value: 'new' } })
  await user.upload(picker, new File(['2'], 'b'))
  finish()
  await waitFor(() => expect(revoke).toHaveBeenCalledWith('blob:a'))
  expect(input).toHaveValue('new')
  expect(revoke).not.toHaveBeenCalledWith('blob:b')
})
