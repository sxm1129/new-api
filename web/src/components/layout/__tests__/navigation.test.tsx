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
import userEvent from '@testing-library/user-event'
import { expect, test } from 'vitest'

import { STATUS_QUERY_KEY } from '@/lib/status-query'

import { PublicNavigation } from '../components/public-navigation'

test('inserting a same-name navigation link preserves the focused destination', async () => {
  const client = new QueryClient()
  client.setQueryData(STATUS_QUERY_KEY, {
    HeaderNavModules: {
      home: false,
      console: false,
      pricing: false,
      rankings: false,
      docs: false,
    },
  })
  const user = userEvent.setup()
  const docs = {
    title: 'Docs',
    external: true,
    href: 'https://example.org/docs',
  }
  const api = { ...docs, href: 'https://example.org/api' }
  const { rerender } = render(
    <QueryClientProvider client={client}>
      <PublicNavigation links={[docs]} />
    </QueryClientProvider>
  )
  await user.tab()
  expect(screen.getByRole('link', { name: 'Docs' })).toHaveFocus()
  rerender(
    <QueryClientProvider client={client}>
      <PublicNavigation links={[api, docs]} />
    </QueryClientProvider>
  )
  expect(screen.getAllByRole('link', { name: 'Docs' })).toHaveLength(2)
  expect(document.activeElement).toHaveAttribute('href', docs.href)
})
