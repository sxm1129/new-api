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
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, expect, test } from 'vitest'

import { STATUS_QUERY_KEY } from '@/lib/status-query'
import { useSystemConfigStore } from '@/stores/system-config-store'

import { Footer } from '../components/footer'

const initialState = useSystemConfigStore.getState()

afterEach(() => {
  cleanup()
  useSystemConfigStore.setState(initialState)
  useSystemConfigStore.persist.clearStorage()
})

test('custom footer keeps formatted links and attribution while removing active content', async () => {
  const client = new QueryClient()
  client.setQueryData(STATUS_QUERY_KEY, { privacy_policy_enabled: true })
  useSystemConfigStore.getState().setConfig({
    footerHtml:
      '<a href="https://example.org"><strong>Help</strong></a><img alt="Brand" onerror="alert(1)"><script>alert(2)</script>',
  })
  const router = createRouter({
    routeTree: createRootRoute({ component: () => <Footer /> }),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
  const footer = await screen.findByRole('contentinfo')
  expect(screen.getByRole('link', { name: 'Privacy Policy' })).toHaveAttribute(
    'href',
    '/privacy-policy'
  )
  expect(screen.getByRole('link', { name: 'Help' })).toHaveAttribute(
    'href',
    'https://example.org'
  )
  expect(footer.querySelector('strong')).toHaveTextContent('Help')
  expect(screen.getByRole('link', { name: 'New API' })).toHaveAttribute(
    'href',
    'https://github.com/QuantumNous/new-api'
  )
  expect(screen.getByRole('img', { name: 'Brand' })).not.toHaveAttribute(
    'onerror'
  )
  expect(footer.querySelector('script')).toBeNull()
})

test('default footer shows LFMaas brand while keeping New API attribution', async () => {
  const client = new QueryClient()
  client.setQueryData(STATUS_QUERY_KEY, {})
  useSystemConfigStore.getState().setConfig({ systemName: '', footerHtml: '' })
  const router = createRouter({
    routeTree: createRootRoute({ component: () => <Footer /> }),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  )
  await screen.findByRole('contentinfo')
  expect(screen.getByText('LFMaas')).toBeInTheDocument()
  expect(screen.getByRole('link', { name: 'New API' })).toHaveAttribute(
    'href',
    'https://github.com/QuantumNous/new-api'
  )
})
