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
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { userEvent } from '@testing-library/user-event'
import { afterEach, expect, test, vi } from 'vitest'

import {
  PromptInput,
  PromptInputAttachments,
  PromptInputProvider,
  PromptInputSubmit,
  PromptInputTextarea,
} from '../prompt-input'

afterEach(() => {
  vi.unstubAllGlobals()
})

function mockFileUrls() {
  const revoke = vi.fn()
  vi.stubGlobal(
    'URL',
    class extends URL {
      static createObjectURL(file: File) {
        return `blob:${file.name}`
      }
      static revokeObjectURL = revoke
    }
  )
  return revoke
}

test('adding a second attachment keeps the first readable until explicitly removed or unmounted', async () => {
  const revoke = mockFileUrls()
  const user = userEvent.setup()
  const view = render(
    <PromptInput onSubmit={vi.fn()}>
      <PromptInputTextarea />
      <PromptInputAttachments>
        {(file) => <span>{file.filename}</span>}
      </PromptInputAttachments>
    </PromptInput>
  )
  const input = screen.getByLabelText('Upload files')
  await user.upload(input, new File(['a'], 'a.txt'))
  await user.upload(input, new File(['b'], 'b.txt'))
  expect(revoke).not.toHaveBeenCalled()
  await user.click(screen.getByRole('textbox'))
  await user.keyboard('{Backspace}')
  expect(screen.getByText('a.txt')).toBeInTheDocument()
  expect(screen.queryByText('b.txt')).not.toBeInTheDocument()
  expect(revoke.mock.calls).toEqual([['blob:b.txt']])
  view.unmount()
  expect(revoke.mock.calls).toEqual([['blob:b.txt'], ['blob:a.txt']])
})

test('a failed attachment read keeps the message available for retry and never submits partial content', async () => {
  const user = userEvent.setup()
  const revoke = mockFileUrls()
  const onSubmit = vi.fn()
  const onError = vi.fn()
  const file = new File(['abc'], 'a.txt', { type: 'text/plain' })
  vi.stubGlobal(
    'fetch',
    vi
      .fn()
      .mockRejectedValueOnce(new Error('Read failed'))
      .mockResolvedValue({ ok: true, blob: async () => file })
  )
  render(
    <PromptInput onSubmit={onSubmit} onError={onError}>
      <PromptInputTextarea />
      <PromptInputSubmit />
    </PromptInput>
  )
  await user.upload(screen.getByLabelText('Upload files'), file)
  await user.type(screen.getByRole('textbox'), 'Hello')
  await user.click(screen.getByRole('button', { name: 'Submit' }))
  await waitFor(() =>
    expect(onError).toHaveBeenCalledWith(
      expect.objectContaining({ code: 'file_read' })
    )
  )
  expect(screen.getByRole('textbox')).toHaveValue('Hello')
  expect(onSubmit).not.toHaveBeenCalled()
  expect(revoke).not.toHaveBeenCalled()
  await user.click(screen.getByRole('button', { name: 'Submit' }))
  await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1))
  expect(onSubmit.mock.calls[0][0]).toEqual({
    text: 'Hello',
    files: [
      {
        type: 'file',
        mediaType: 'text/plain',
        filename: 'a.txt',
        url: 'data:text/plain;base64,YWJj',
      },
    ],
  })
  expect(revoke.mock.calls).toEqual([['blob:a.txt']])
  expect(screen.getByRole('textbox')).toHaveValue('')
})

test('a pending submission does not clear the next provider draft or its attachments', async () => {
  const user = userEvent.setup()
  const revoke = mockFileUrls()
  let finish: () => void = () => {}
  const pending = new Promise<void>((resolve) => {
    finish = resolve
  })
  const submit = vi.fn(() => pending)
  const view = render(
    <PromptInputProvider initialInput='First'>
      <PromptInput onSubmit={submit}>
        <PromptInputTextarea />
        <PromptInputAttachments>
          {(file) => <span>{file.filename}</span>}
        </PromptInputAttachments>
        <PromptInputSubmit />
      </PromptInput>
    </PromptInputProvider>
  )
  await user.click(screen.getByRole('button', { name: 'Submit' }))
  expect(submit).toHaveBeenCalledOnce()
  fireEvent.change(screen.getByRole('textbox'), { target: { value: 'Second' } })
  await user.upload(
    screen.getByLabelText('Upload files'),
    new File(['b'], 'b.txt')
  )
  await act(async () => {
    finish()
    await pending
  })
  expect(screen.getByRole('textbox')).toHaveValue('Second')
  expect(screen.getByText('b.txt')).toBeInTheDocument()
  expect(revoke).not.toHaveBeenCalled()
  view.unmount()
  expect(revoke.mock.calls).toEqual([['blob:b.txt']])
})

test.each([false, true])(
  'dropping on a prompt adds each file once with globalDrop=%s and keeps the configured limit',
  (globalDrop) => {
    mockFileUrls()
    const onError = vi.fn()
    render(
      <PromptInput
        globalDrop={globalDrop}
        maxFiles={1}
        onSubmit={vi.fn()}
        onError={onError}
      >
        <PromptInputTextarea />
        <PromptInputAttachments>
          {(file) => <span>{file.filename}</span>}
        </PromptInputAttachments>
      </PromptInput>
    )
    fireEvent.drop(screen.getByRole('textbox'), {
      dataTransfer: {
        types: ['Files'],
        files: [new File(['a'], 'a.txt'), new File(['b'], 'b.txt')],
      },
    })
    expect(screen.getByText('a.txt')).toBeInTheDocument()
    expect(screen.queryByText('b.txt')).not.toBeInTheDocument()
    expect(onError.mock.calls).toEqual([
      [expect.objectContaining({ code: 'max_files' })],
    ])
  }
)

test('a provider-backed prompt enforces size and count limits across uploads and paste', async () => {
  mockFileUrls()
  const onError = vi.fn()
  const user = userEvent.setup()
  render(
    <PromptInputProvider>
      <PromptInput
        maxFileSize={3}
        maxFiles={1}
        onSubmit={vi.fn()}
        onError={onError}
      >
        <PromptInputTextarea />
        <PromptInputAttachments>
          {(file) => <span>{file.filename}</span>}
        </PromptInputAttachments>
      </PromptInput>
    </PromptInputProvider>
  )
  const input = screen.getByLabelText('Upload files')
  await user.upload(input, new File(['abcd'], 'large.txt'))
  expect(screen.queryByText('large.txt')).not.toBeInTheDocument()
  await user.upload(input, new File(['abc'], 'ok.txt'))
  expect(screen.getByText('ok.txt')).toBeVisible()
  fireEvent.paste(screen.getByRole('textbox'), {
    clipboardData: {
      items: [{ kind: 'file', getAsFile: () => new File(['b'], 'extra.txt') }],
    },
  })
  expect(screen.queryByText('extra.txt')).not.toBeInTheDocument()
  expect(onError.mock.calls.map(([event]) => event.code)).toEqual([
    'max_file_size',
    'max_files',
  ])
})
