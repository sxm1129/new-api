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
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { toast } from 'sonner'
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'
import { useAuthStore } from '@/stores/auth-store'

import { CHANNEL_STATUS } from '../../constants'
import { channelsQueryKeys } from '../../lib'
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

const getAnimationsDescriptor = Object.getOwnPropertyDescriptor(
  HTMLElement.prototype,
  'getAnimations'
)

beforeEach(() => {
  Object.defineProperty(HTMLElement.prototype, 'getAnimations', {
    configurable: true,
    value: () => [],
  })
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
  if (getAnimationsDescriptor) {
    Object.defineProperty(
      HTMLElement.prototype,
      'getAnimations',
      getAnimationsDescriptor
    )
  } else {
    Reflect.deleteProperty(HTMLElement.prototype, 'getAnimations')
  }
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

  test('pressing Space or Enter inside supplier header controls does not toggle the accordion', async () => {
    const channels: Channel[] = [
      makeChannel({
        id: 1,
        name: '360商中-多模型渠道',
        tag: '360商中',
        models:
          'gpt-5,gpt-5-mini,claude-opus-4.8,gemini-2.5-pro,deepseek-v4,qwen3.6-plus',
        group: 'default',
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

    const user = userEvent.setup()
    const accordionTrigger = screen.getByRole('button', { name: /360商中/ })
    expect(accordionTrigger).toHaveAttribute('aria-expanded', 'false')

    // Open models preview popover and type Space / Enter in its search input
    const modelsButton = screen.getByRole('button', { name: '6 models' })
    expect(accordionTrigger.contains(modelsButton)).toBe(false)
    await user.click(modelsButton)
    const searchInput = await screen.findByPlaceholderText('Filter models...')
    await user.click(searchInput)
    await user.keyboard('gpt{Space}{Enter}')
    expect(accordionTrigger).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByText('360商中-多模型渠道')).not.toBeInTheDocument()

    // Tag action button is outside the accordion trigger and keyboard activation does not toggle
    await user.keyboard('{Escape}')
    const editTagButton = screen.getByRole('button', { name: 'Edit Tag' })
    expect(accordionTrigger.contains(editTagButton)).toBe(false)
    editTagButton.focus()
    await user.keyboard('{Enter}')
    expect(accordionTrigger).toHaveAttribute('aria-expanded', 'false')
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

  test('quick toggle and quick test buttons invoke channel actions with expected arguments and invalidate routing queries', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default'] } }
      }
      if (url === '/api/channel/model-routing') {
        return {
          data: {
            success: true,
            data: {
              summary: {
                total_models: 1,
                active_models: 1,
                single_point_models: 1,
                disabled_only_models: 0,
              },
              items: [
                {
                  model: 'claude-opus-4.8',
                  enabled_count: 1,
                  total_count: 1,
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
      if (url === '/api/channel/test/10') {
        return {
          data: {
            success: true,
            message: '',
            data: { response_time: 245 },
          },
        }
      }
      return { data: { success: true, data: [] } }
    })
    const postSpy = vi
      .spyOn(api, 'post')
      .mockResolvedValue({ data: { success: true, message: '' } })
    const toastSuccess = vi.spyOn(toast, 'success')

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
    const invalidateSpy = vi.spyOn(client, 'invalidateQueries')

    render(
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    )

    expect(await screen.findByText('claude-opus-4.8')).toBeVisible()

    const user = userEvent.setup()

    // Quick test passes channel ID, channelName, testModel, and invalidates routing queries
    await user.click(screen.getByRole('button', { name: 'Test Model' }))
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith(
        '/api/channel/test/10',
        expect.objectContaining({
          params: { model: 'claude-opus-4.8' },
        })
      )
    })
    expect(toastSuccess).toHaveBeenCalledWith(
      'Channel 鲸彩-Claude专线 model claude-opus-4.8 test succeeded',
      { description: 'Response time: 245 ms' }
    )
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: channelsQueryKeys.modelRoutings(),
    })

    invalidateSpy.mockClear()

    // Quick toggle passes channel ID, current status, and queryClient (invalidates both lists and routing)
    await user.click(screen.getByRole('button', { name: 'Disable' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        '/api/channel/10/status',
        { status: CHANNEL_STATUS.MANUAL_DISABLED },
        expect.anything()
      )
    })
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: channelsQueryKeys.lists(),
    })
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: channelsQueryKeys.modelRoutings(),
    })
  })

  test('keeps vendor filter clearable when selectedVendor leaves 1 or fewer vendors and resets status when switching from Unavailable to Single-Point', async () => {
    const routingParams: Array<Record<string, unknown> | undefined> = []
    vi.spyOn(api, 'get').mockImplementation(async (url, config) => {
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default'] } }
      }
      if (url === '/api/channel/model-routing') {
        routingParams.push(
          config?.params as Record<string, unknown> | undefined
        )
        return {
          data: {
            success: true,
            data: {
              summary: {
                total_models: 2,
                active_models: 1,
                single_point_models: 1,
                disabled_only_models: 1,
              },
              items: [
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
        initialEntries: ['/channels/?view=model-routing&vendor=Anthropic'],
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

    // Selected vendor has no items in the 1-vendor response, yet All Vendors pill remains visible to escape
    expect(await screen.findByText('No matching models')).toBeVisible()
    const allVendorsButton = screen.getByRole('button', {
      name: /All Vendors/,
    })

    const user = userEvent.setup()
    await user.click(allVendorsButton)
    expect(await screen.findByText('gpt-5.2')).toBeVisible()

    // Clicking Unavailable then Single-Point resets status from disabled to all (no empty trap)
    await user.click(screen.getByRole('button', { name: /Unavailable/ }))
    await waitFor(() => {
      expect(routingParams.at(-1)).toMatchObject({ status: 'disabled' })
    })

    await user.click(screen.getByRole('button', { name: /Single-Point/ }))
    await waitFor(() => {
      expect(routingParams.at(-1)).toMatchObject({ single_point_only: true })
      expect(routingParams.at(-1)?.status).toBeUndefined()
    })
  })
})
