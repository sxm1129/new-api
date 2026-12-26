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
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'

import { TooltipProvider } from '@/components/ui/tooltip'
import { ThemeProvider } from '@/context/theme-provider'
import { api } from '@/lib/api'
import { STATUS_QUERY_KEY } from '@/lib/status-query'

import { Rankings } from '../index'

// Empty history should never reach the browser canvas renderer.
vi.mock('@visactor/react-vchart', () => ({
  VChart: () => {
    throw new Error('Unexpected chart for empty history')
  },
}))

vi.mock('@visactor/vchart', () => ({
  ThemeManager: { setCurrentTheme: vi.fn() },
}))

let client: QueryClient

afterEach(() => {
  cleanup()
  client.clear()
  vi.restoreAllMocks()
  window.localStorage.clear()
})

it('falls back to the week for an invalid period and recovers from an error on period change', async () => {
  const user = userEvent.setup()
  vi.spyOn(window, 'scrollTo').mockImplementation(() => {})
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  client.setQueryData(STATUS_QUERY_KEY, {})
  client.setQueryData(['notice'], { success: true, data: '' })
  const get = vi
    .spyOn(api, 'get')
    .mockRejectedValue(new Error('Unexpected request'))
    .mockRejectedValueOnce(new Error('No weekly data'))
    .mockResolvedValueOnce({
      data: {
        success: true,
        data: {
          models: [],
          vendors: [],
          top_movers: [],
          top_droppers: [],
          models_history: { points: [], models: [], buckets: 0 },
          vendor_share_history: { points: [], vendors: [], buckets: 0 },
        },
      },
    })
  const root = createRootRoute()
  const route = createRoute({
    getParentRoute: () => root,
    path: 'rankings/',
    component: Rankings,
  })
  const router = createRouter({
    routeTree: root.addChildren([route]),
    history: createMemoryHistory({
      initialEntries: ['/rankings?period=invalid'],
    }),
  })
  await router.load()

  render(
    <QueryClientProvider client={client}>
      <ThemeProvider>
        <TooltipProvider>
          <RouterProvider router={router} />
        </TooltipProvider>
      </ThemeProvider>
    </QueryClientProvider>
  )

  expect(await screen.findByText('No weekly data')).toBeVisible()
  expect(
    screen.getByRole('tab', { name: 'Week', selected: true })
  ).toBeVisible()
  expect(get).toHaveBeenCalledWith('/api/rankings', {
    params: { period: 'week' },
  })

  await user.click(screen.getByRole('tab', { name: 'Month' }))
  expect(
    await screen.findByRole('heading', { name: 'Top Models' })
  ).toBeVisible()
  expect(
    screen.getByRole('tab', { name: 'Month', selected: true })
  ).toBeVisible()
  expect(get).toHaveBeenCalledWith('/api/rankings', {
    params: { period: 'month' },
  })
  expect(screen.queryByText('No weekly data')).not.toBeInTheDocument()
})
