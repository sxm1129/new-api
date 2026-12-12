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
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'
import { useAuthStore } from '@/stores/auth-store'

import { CHANNEL_STATUS } from '../../constants'
import type { Channel } from '../../types'
import { ChannelsProvider } from '../channels-provider'
import { ModelRoutingView } from '../model-routing-view'
import { ProviderGroupTree } from '../provider-group-tree'

function makeChannel(overrides: Partial<Channel>): Channel {
  return {
    id: 1,
    type: 60,
    key: '',
    status: CHANNEL_STATUS.ENABLED,
    name: '360商中-文本低价档',
    created_time: 0,
    test_time: 0,
    response_time: 320,
    other: '',
    balance: 120,
    balance_updated_time: 1700000000,
    models: 'deepseek-v4-flash,qwen3.6-plus',
    group: 'default',
    used_quota: 500000,
    other_info: '',
    remark: '',
    max_input_tokens: 0,
    channel_info: {
      is_multi_key: false,
      multi_key_size: 0,
      multi_key_polling_index: 0,
      multi_key_mode: 'random',
    },
    settings: '{}',
    ...overrides,
  }
}

beforeEach(() => {
  localStorage.clear()
  useAuthStore.getState().auth.setUser({
    id: 1,
    username: 'root',
    display_name: 'Root',
    role: 100,
    group: 'default',
  })
})

afterEach(() => {
  vi.restoreAllMocks()
  localStorage.clear()
})

describe('ProviderGroupTree', () => {
  test('starts collapsed by default, expands on click, and hides tag actions for untagged channels', async () => {
    const channels: Channel[] = [
      makeChannel({
        id: 1,
        name: '360商中-文本低价档',
        tag: '360商中',
        setting: '{"cost_multiplier":0.33}',
        models: 'deepseek-v4-flash,qwen3.6-plus',
        group: 'default',
      }),
      makeChannel({
        id: 2,
        name: '手工测试渠道',
        tag: '',
        setting: '{}',
        models: 'gpt-5.2',
        group: 'internal',
      }),
    ]

    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })

    render(
      <QueryClientProvider client={client}>
        <ChannelsProvider>
          <ProviderGroupTree
            channels={channels}
            isLoading={false}
            isFetching={false}
            autoExpand={false}
            selectedIds={new Set()}
            onToggleSelect={() => {}}
            batchMode={false}
          />
        </ChannelsProvider>
      </QueryClientProvider>
    )

    // Both supplier headers visible, child rows initially collapsed
    const supplierHeader = screen.getByRole('button', { name: /360商中/ })
    expect(supplierHeader).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByText('360商中-文本低价档')).not.toBeInTheDocument()

    // Untagged header renders without tag edit button
    const untaggedHeader = screen.getByRole('button', {
      name: /Untagged Channels/,
    })
    expect(
      within(untaggedHeader).queryByRole('button', { name: 'Edit Tag' })
    ).not.toBeInTheDocument()

    // Expanding supplier reveals child channel, models, and friendly group
    const user = userEvent.setup()
    await user.click(supplierHeader)
    expect(supplierHeader).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('360商中-文本低价档')).toBeVisible()
    expect(screen.getByText('deepseek-v4-flash')).toBeVisible()

    // Expand All expands untagged supplier too
    await user.click(screen.getByRole('button', { name: 'Expand All' }))
    expect(screen.getByText('手工测试渠道')).toBeVisible()

    // Collapse All collapses all suppliers
    await user.click(screen.getByRole('button', { name: 'Collapse All' }))
    expect(screen.queryByText('360商中-文本低价档')).not.toBeInTheDocument()
  })
})

describe('ModelRoutingView', () => {
  test('renders routing summary, vendor filter, co-primary share, and upstream model redirect', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default', 'internal'] } }
      }
      if (url === '/api/channel/model-routing') {
        return {
          data: {
            success: true,
            data: {
              summary: {
                total_models: 2,
                active_models: 2,
                single_point_models: 1,
                disabled_only_models: 0,
              },
              items: [
                {
                  model: 'claude-opus-4.8',
                  enabled_count: 2,
                  total_count: 2,
                  min_cost_multiplier: 0.39,
                  groups: ['default'],
                  channels: [
                    {
                      id: 10,
                      name: '鲸彩-Claude专线',
                      tag: '鲸彩',
                      type: 60,
                      status: 1,
                      priority: 650,
                      weight: 100,
                      cost_multiplier: 0.39,
                      group: 'default',
                      response_time: 800,
                      test_time: 1700000000,
                      upstream_model: 'claude-opus-4-6-20260205',
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.68,
                    },
                    {
                      id: 11,
                      name: '360商中-文本高价档',
                      tag: '360商中',
                      type: 60,
                      status: 1,
                      priority: 650,
                      weight: 100,
                      cost_multiplier: 0.78,
                      group: 'default',
                      response_time: 900,
                      test_time: 1700000000,
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.32,
                    },
                  ],
                },
                {
                  model: 'gpt-5.2',
                  enabled_count: 1,
                  total_count: 1,
                  min_cost_multiplier: 0.5,
                  groups: ['default'],
                  channels: [
                    {
                      id: 12,
                      name: '360商中-文本低价档',
                      tag: '360商中',
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 100,
                      cost_multiplier: 0.5,
                      group: 'default',
                      response_time: 500,
                      test_time: 1700000000,
                      tier_rank: 1,
                      tier_role: 'primary',
                      estimated_share: 1,
                    },
                  ],
                },
              ],
            },
          },
        }
      }
      return { data: { success: true, data: [] } }
    })

    const root = createRootRoute()
    const authenticated = createRoute({
      getParentRoute: () => root,
      id: '_authenticated',
    })
    const channelsRoute = createRoute({
      getParentRoute: () => authenticated,
      path: '/channels/',
      validateSearch: (s) => ({
        view: 'model-routing' as const,
        vendor: '',
        singlePointOnly: false,
        ...s,
      }),
      component: () => (
        <ChannelsProvider>
          <ModelRoutingView />
        </ChannelsProvider>
      ),
    })
    const router = createRouter({
      routeTree: root.addChildren([authenticated.addChildren([channelsRoute])]),
      history: createMemoryHistory({
        initialEntries: ['/channels/?view=model-routing'],
      }),
    })
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })

    render(
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    )

    expect(await screen.findByText('claude-opus-4.8')).toBeVisible()
    expect(screen.getByText('claude-opus-4-6-20260205')).toBeVisible()
    expect(screen.getByText('Co-Primary · 68%')).toBeVisible()
    expect(screen.getByText('Primary')).toBeVisible()
    expect(screen.getByText('鲸彩-Claude专线')).toBeVisible()
  })
})
