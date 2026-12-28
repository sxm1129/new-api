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
  RouterContextProvider,
} from '@tanstack/react-router'
import { render, screen } from '@testing-library/react'
import { useEffect } from 'react'
import { afterEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { ChannelsProvider, useChannels } from '../channels-provider'
import { TagBatchEditDialog } from '../dialogs/tag-batch-edit-dialog'

vi.mock('@/lib/api', () => ({
  api: {
    get: vi.fn(async (url: string) => {
      if (String(url).includes('/api/channel/tag/models')) {
        throw new Error('load failed')
      }
      return { data: { success: true, data: [] } }
    }),
    put: vi.fn(async () => ({ data: { success: true } })),
    post: vi.fn(),
    delete: vi.fn(),
  },
}))

function Harness() {
  const { setCurrentTag } = useChannels()
  useEffect(() => {
    setCurrentTag('alpha')
  }, [setCurrentTag])
  return <TagBatchEditDialog open onOpenChange={() => undefined} />
}

afterEach(() => {
  vi.clearAllMocks()
})

test('disables save when the tag fails to load', async () => {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  const router = createRouter({
    routeTree: createRootRoute(),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })

  render(
    <QueryClientProvider client={client}>
      <RouterContextProvider router={router}>
        <ChannelsProvider>
          <Harness />
        </ChannelsProvider>
      </RouterContextProvider>
    </QueryClientProvider>
  )

  const save = await screen.findByRole('button', { name: 'Save Changes' })
  expect(save).toBeDisabled()
  expect(api.put).not.toHaveBeenCalled()
})
