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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import { afterEach, expect, test, vi } from 'vitest'

import { STATUS_QUERY_KEY } from '@/lib/status-query'
import { Route } from '@/routes/_authenticated/chat/$chatId'
import { useAuthStore } from '@/stores/auth-store'

afterEach(() => {
  useAuthStore.setState(useAuthStore.getInitialState(), true)
})

function renderChat(template: string) {
  const client = new QueryClient()
  client.setQueryData(STATUS_QUERY_KEY, { chats: [{ Demo: template }] })
  useAuthStore.getState().auth.setUser({ id: 7, username: 'tester', role: 1 })
  client.setQueryData(['chat-active-key', 7], 'sk-test-only')
  vi.spyOn(Route, 'useParams').mockReturnValue({ chatId: '0' })
  const Chat = Route.options.component
  if (!Chat) throw new Error('Missing chat page')
  render(
    <QueryClientProvider client={client}>
      <Chat />
    </QueryClientProvider>
  )
}

test('an embedded chat keeps the configured destination isolated and the new-tab fallback credential-free', () => {
  renderChat('https://chat.example.com/provider?token={key}#settings')
  const frame = screen.getByTitle('Chat preset: Demo')
  expect(frame).toHaveAttribute(
    'src',
    'https://chat.example.com/provider?token=sk-test-only#settings'
  )
  const sandbox = frame.getAttribute('sandbox')?.split(' ')
  expect(sandbox).toEqual(
    expect.arrayContaining(['allow-scripts', 'allow-forms'])
  )
  expect(sandbox).not.toContain('allow-same-origin')
  expect(sandbox).not.toContain('allow-top-navigation')
  expect(frame).toHaveAttribute('referrerpolicy', 'no-referrer')
  const open = screen.getByRole('link', { name: /Open in new tab/ })
  expect(open).toHaveAttribute('target', '_blank')
  expect(open).toHaveAttribute('rel', 'noopener noreferrer')
  expect(open).toHaveProperty('href', 'https://chat.example.com/')
})

test('a malformed web preset shows a recoverable error instead of an unusable frame', () => {
  renderChat('https://')
  expect(screen.getByRole('alert')).toHaveTextContent('Unable to open chat')
  expect(screen.queryByTitle('Chat preset: Demo')).not.toBeInTheDocument()
  expect(screen.queryByRole('link')).not.toBeInTheDocument()
})
