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
import { cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import i18next from 'i18next'
import { afterEach, beforeAll, describe, expect, test, vi } from 'vitest'

import { TooltipProvider } from '@/components/ui/tooltip'

import type { Message } from '../../../types'
import { PlaygroundChat } from '../playground-chat'

const errorMessages: Message[] = [
  {
    key: 'u1',
    from: 'user',
    versions: [{ id: 'uv1', content: 'hi' }],
  },
  {
    key: 'a1',
    from: 'assistant',
    status: 'error',
    versions: [{ id: 'av1', content: 'boom' }],
  },
]

describe('PlaygroundChat error message actions', () => {
  beforeAll(() => {
    i18next.addResourceBundle('en', 'translation', {
      Retry: 'Retry',
      Edit: 'Edit',
      Delete: 'Delete',
    })
  })

  afterEach(() => {
    cleanup()
  })

  test('disables only Retry when chat is unsupported and not generating', async () => {
    const user = userEvent.setup()
    const onRegenerateMessage = vi.fn()
    const onEditMessage = vi.fn()
    const onDeleteMessage = vi.fn()

    render(
      <TooltipProvider>
        <PlaygroundChat
          messages={errorMessages}
          isChatUnsupported
          isGenerating={false}
          onRegenerateMessage={onRegenerateMessage}
          onEditMessage={onEditMessage}
          onDeleteMessage={onDeleteMessage}
        />
      </TooltipProvider>
    )

    const retryBtn = screen.getByRole('button', { name: 'Retry' })
    const errorActions = retryBtn.parentElement
    if (!errorActions) {
      throw new Error('Expected Retry button to have a parent container')
    }
    const scoped = within(errorActions)
    const editBtn = scoped.getByRole('button', { name: 'Edit' })
    const deleteBtn = scoped.getByRole('button', { name: 'Delete' })

    expect(retryBtn).toBeDisabled()
    expect(editBtn).toBeEnabled()
    expect(deleteBtn).toBeEnabled()

    await user.click(editBtn)
    await user.click(deleteBtn)
    expect(onEditMessage).toHaveBeenCalledWith(errorMessages[0])
    expect(onDeleteMessage).toHaveBeenCalledWith(errorMessages[1])
    expect(onRegenerateMessage).not.toHaveBeenCalled()
  })

  test('disables Retry, Edit, and Delete while generating', () => {
    render(
      <TooltipProvider>
        <PlaygroundChat
          messages={errorMessages}
          isChatUnsupported={false}
          isGenerating
          onRegenerateMessage={() => undefined}
          onEditMessage={() => undefined}
          onDeleteMessage={() => undefined}
        />
      </TooltipProvider>
    )

    const retryBtn = screen.getByRole('button', { name: 'Retry' })
    const errorActions = retryBtn.parentElement
    if (!errorActions) {
      throw new Error('Expected Retry button to have a parent container')
    }
    const scoped = within(errorActions)

    expect(retryBtn).toBeDisabled()
    expect(scoped.getByRole('button', { name: 'Edit' })).toBeDisabled()
    expect(scoped.getByRole('button', { name: 'Delete' })).toBeDisabled()
  })
})
