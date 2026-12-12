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
import i18n from 'i18next'
import { useState } from 'react'
import { toast } from 'sonner'
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest'

import { TooltipProvider } from '@/components/ui/tooltip'
import { api } from '@/lib/api'
import { Route as ChannelsRoute } from '@/routes/_authenticated/channels'
import { useAuthStore } from '@/stores/auth-store'

import { CHANNEL_STATUS } from '../../constants'
import { channelsQueryKeys } from '../../lib'
import type { Channel } from '../../types'
import { SupplierCostRangeBadge } from '../channel-cost-badge'
import { ChannelGroupBadge } from '../channel-group-badge'
import { ChannelPriorityContext } from '../channel-priority-context'
import {
  ChannelPriorityHandle,
  ChannelPriorityModeToggle,
} from '../channel-priority-controls'
import { ChannelsProvider, useChannels } from '../channels-provider'
import { DataTableRowActions } from '../data-table-row-actions'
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

  test('autoExpand does not snap manually collapsed suppliers back open on refetch with same filter key', async () => {
    const initialChannels: Channel[] = [
      makeChannel({ id: 1, name: '360-A', tag: '360商中' }),
      makeChannel({ id: 2, name: '鲸彩-A', tag: '鲸彩' }),
    ]
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })

    const { rerender } = render(
      <QueryClientProvider client={client}>
        <ChannelsProvider>
          <ProviderGroupTree
            channels={initialChannels}
            isLoading={false}
            isFetching={false}
            autoExpand
            autoExpandKey='gpt'
            selectedIds={new Set()}
            onToggleSelect={() => {}}
            batchMode={false}
          />
        </ChannelsProvider>
      </QueryClientProvider>
    )

    const supplier360 = screen.getByRole('button', { name: /360商中/ })
    expect(supplier360).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('360-A')).toBeVisible()

    // Operator manually collapses 360商中
    const user = userEvent.setup()
    await user.click(supplier360)
    expect(supplier360).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByText('360-A')).not.toBeInTheDocument()

    // Background refetch returns a new channels array reference under the same filter key
    const refetchedChannels: Channel[] = [
      makeChannel({ id: 1, name: '360-A', tag: '360商中', response_time: 180 }),
      makeChannel({ id: 2, name: '鲸彩-A', tag: '鲸彩', response_time: 210 }),
    ]
    rerender(
      <QueryClientProvider client={client}>
        <ChannelsProvider>
          <ProviderGroupTree
            channels={refetchedChannels}
            isLoading={false}
            isFetching={false}
            autoExpand
            autoExpandKey='gpt'
            selectedIds={new Set()}
            onToggleSelect={() => {}}
            batchMode={false}
          />
        </ChannelsProvider>
      </QueryClientProvider>
    )

    // Collapsed supplier stays collapsed instead of snapping open
    expect(supplier360).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByText('360-A')).not.toBeInTheDocument()

    // Changing the filter signature triggers a fresh auto-expand
    rerender(
      <QueryClientProvider client={client}>
        <ChannelsProvider>
          <ProviderGroupTree
            channels={refetchedChannels}
            isLoading={false}
            isFetching={false}
            autoExpand
            autoExpandKey='claude'
            selectedIds={new Set()}
            onToggleSelect={() => {}}
            batchMode={false}
          />
        </ChannelsProvider>
      </QueryClientProvider>
    )
    expect(supplier360).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('360-A')).toBeVisible()
  })

  test('supports supplier-level and page-level batch selection without toggling collapsed accordions', async () => {
    const channels: Channel[] = [
      makeChannel({ id: 1, name: '360-低价', tag: '360商中' }),
      makeChannel({ id: 2, name: '360-高价', tag: '360商中' }),
      makeChannel({ id: 3, name: '鲸彩-专线', tag: '鲸彩' }),
    ]
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })

    function BatchTreeHarness() {
      const [selected, setSelected] = useState<Set<number>>(() => new Set())
      return (
        <QueryClientProvider client={client}>
          <ChannelsProvider>
            <ProviderGroupTree
              channels={channels}
              isLoading={false}
              isFetching={false}
              autoExpand={false}
              selectedIds={selected}
              onToggleSelect={(id, checked) => {
                setSelected((prev) => {
                  const next = new Set(prev)
                  if (checked) next.add(id)
                  else next.delete(id)
                  return next
                })
              }}
              onToggleSelectMany={(ids, checked) => {
                setSelected((prev) => {
                  const next = new Set(prev)
                  for (const id of ids) {
                    if (checked) next.add(id)
                    else next.delete(id)
                  }
                  return next
                })
              }}
              batchMode
            />
            <output data-testid='selected-ids'>
              {[...selected].sort((a, b) => a - b).join(',')}
            </output>
          </ChannelsProvider>
        </QueryClientProvider>
      )
    }

    render(<BatchTreeHarness />)
    const user = userEvent.setup()

    const supplierTrigger = screen.getByRole('button', { name: /360商中/ })
    const supplierCheckbox = screen.getByRole('checkbox', {
      name: 'Select all channels in 360商中',
    })
    const selectAllPageCheckbox = screen.getByRole('checkbox', {
      name: 'Select all on page',
    })

    // Supplier checkbox sits outside the accordion button
    expect(supplierTrigger.contains(supplierCheckbox)).toBe(false)
    expect(supplierTrigger).toHaveAttribute('aria-expanded', 'false')

    // 1-click selects entire collapsed supplier without expanding it
    await user.click(supplierCheckbox)
    expect(supplierTrigger).toHaveAttribute('aria-expanded', 'false')
    expect(screen.getByTestId('selected-ids')).toHaveTextContent('1,2')
    expect(supplierCheckbox).toHaveAttribute('aria-checked', 'true')
    expect(selectAllPageCheckbox).toHaveAttribute('aria-checked', 'mixed')

    // Select all on page checks the remaining supplier too, then toggles all off
    await user.click(selectAllPageCheckbox)
    expect(screen.getByTestId('selected-ids')).toHaveTextContent('1,2,3')
    expect(selectAllPageCheckbox).toHaveAttribute('aria-checked', 'true')

    await user.click(selectAllPageCheckbox)
    expect(screen.getByTestId('selected-ids')).toHaveTextContent('')
    expect(selectAllPageCheckbox).toHaveAttribute('aria-checked', 'false')

    // Selecting one child channel puts the supplier checkbox into indeterminate state
    await user.click(supplierTrigger)
    const rowCheckboxes = screen.getAllByRole('checkbox', {
      name: 'Select row',
    })
    await user.click(rowCheckboxes[0])
    expect(screen.getByTestId('selected-ids')).toHaveTextContent('1')
    expect(supplierCheckbox).toHaveAttribute('aria-checked', 'mixed')
  })

  test('displays active/total key count badge on enabled multi-key rows and truncates long supplier names', async () => {
    const longSupplierName =
      'SuperLongEnterpriseSupplierNameForTruncationVerification0123456789'
    const channels: Channel[] = [
      makeChannel({
        id: 5,
        name: '多Key渠道',
        tag: longSupplierName,
        status: CHANNEL_STATUS.ENABLED,
        channel_info: {
          is_multi_key: true,
          multi_key_size: 5,
          multi_key_status_list: { '1': 3, '3': 2 },
          multi_key_polling_index: 0,
          multi_key_mode: 'polling',
        },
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
            autoExpand
            selectedIds={new Set()}
            onToggleSelect={() => {}}
            batchMode={false}
          />
        </ChannelsProvider>
      </QueryClientProvider>
    )

    const supplierLabel = screen.getByTitle(longSupplierName)
    expect(supplierLabel).toHaveClass('truncate')
    expect(screen.getByText('3/5')).toBeVisible()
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

    // Clicking Unavailable uses disabled_only=true (independent of statusFilter)
    await user.click(screen.getByRole('button', { name: /Unavailable/ }))
    await waitFor(() => {
      expect(routingParams.at(-1)).toMatchObject({ disabled_only: true })
      expect(routingParams.at(-1)?.status).toBeUndefined()
    })

    // Clicking Available sets status=enabled and clears disabled_only
    await user.click(screen.getByRole('button', { name: /Available/ }))
    await waitFor(() => {
      expect(routingParams.at(-1)).toMatchObject({ status: 'enabled' })
      expect(routingParams.at(-1)?.disabled_only).toBeUndefined()
    })

    // Switching from Available to Single-Point resets status to all so disabled failover channels remain visible
    await user.click(screen.getByRole('button', { name: /Single-Point/ }))
    await waitFor(() => {
      expect(routingParams.at(-1)).toMatchObject({ single_point_only: true })
      expect(routingParams.at(-1)?.status).toBeUndefined()
      expect(routingParams.at(-1)?.disabled_only).toBeUndefined()
    })

    // Clicking Total Models resets all summary pill filters
    await user.click(screen.getByRole('button', { name: /Total Models/ }))
    await waitFor(() => {
      expect(routingParams.at(-1)?.status).toBeUndefined()
      expect(routingParams.at(-1)?.single_point_only).toBeUndefined()
      expect(routingParams.at(-1)?.disabled_only).toBeUndefined()
    })
  })

  test('renders disjoint pool_id groups separately without cross-pool connectors and flags single_point badge', async () => {
    const longSupplier =
      'VeryLongSupplierNameExceeding110PixelsForEllipsisCheck'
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
                  total_count: 3,
                  single_point: true,
                  min_cost_multiplier: 0.39,
                  groups: ['default', 'internal'],
                  channels: [
                    {
                      id: 10,
                      name: 'Pool1-Primary',
                      tag: longSupplier,
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 100,
                      cost_multiplier: 0.39,
                      group: 'default',
                      response_time: 500,
                      test_time: 1700000000,
                      pool_id: 1,
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.6,
                    },
                    {
                      id: 13,
                      name: 'Pool1-CoPrimary',
                      tag: '同池主路',
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 60,
                      cost_multiplier: 0.5,
                      group: 'default',
                      response_time: 450,
                      test_time: 1700000000,
                      pool_id: 1,
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.4,
                    },
                    {
                      id: 11,
                      name: 'Pool2-Primary',
                      tag: '内部池',
                      type: 60,
                      status: 1,
                      priority: 600,
                      weight: 100,
                      cost_multiplier: 0.5,
                      group: 'internal',
                      response_time: 400,
                      test_time: 1700000000,
                      pool_id: 2,
                      tier_rank: 1,
                      tier_role: 'primary',
                      estimated_share: 1,
                    },
                    {
                      id: 12,
                      name: 'Pool-Disabled',
                      tag: '备份',
                      type: 60,
                      status: 2,
                      priority: 500,
                      weight: 100,
                      cost_multiplier: 1,
                      group: 'default',
                      response_time: 0,
                      test_time: 0,
                      pool_id: 0,
                      tier_rank: 0,
                      tier_role: 'disabled',
                      estimated_share: 0,
                    },
                  ],
                },
                {
                  model: 'gpt-5.2',
                  enabled_count: 2,
                  total_count: 2,
                  single_point: false,
                  min_cost_multiplier: 0.5,
                  groups: ['default'],
                  channels: [
                    {
                      id: 20,
                      name: 'SamePool-A',
                      tag: 'A',
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 100,
                      cost_multiplier: 0.5,
                      group: 'default',
                      response_time: 400,
                      test_time: 1700000000,
                      pool_id: 1,
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.5,
                    },
                    {
                      id: 21,
                      name: 'SamePool-B',
                      tag: 'B',
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 100,
                      cost_multiplier: 0.5,
                      group: 'default',
                      response_time: 400,
                      test_time: 1700000000,
                      pool_id: 1,
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.5,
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
        disabledOnly: false,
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

    const claudeHeading = await screen.findByText('claude-opus-4.8')
    const claudeCard = claudeHeading.closest('section')
    expect(claudeCard).not.toBeNull()
    if (!claudeCard) {
      throw new Error('Expected model routing card section')
    }

    // Even with enabled_count >= 2, a single-channel serving pool displays Single-Point badge
    expect(within(claudeCard).getByText('Single-Point')).toBeVisible()

    // Pools are cleanly separated: Pool 1 renders internal "+" connector, Pool 2 has none, and nothing bridges pools
    const pool1 = claudeCard.querySelector<HTMLElement>(
      '[data-routing-pool="1"]'
    )
    const pool2 = claudeCard.querySelector<HTMLElement>(
      '[data-routing-pool="2"]'
    )
    const disabledPool = claudeCard.querySelector<HTMLElement>(
      '[data-routing-pool="disabled"]'
    )
    expect(pool1).not.toBeNull()
    expect(pool2).not.toBeNull()
    expect(disabledPool).not.toBeNull()
    if (!pool1 || !pool2) {
      throw new Error('Expected pool containers')
    }
    expect(
      within(pool1).getAllByTitle('Same priority tier (weighted split)')
    ).toHaveLength(1)
    expect(
      within(pool2).queryByTitle('Same priority tier (weighted split)')
    ).not.toBeInTheDocument()
    expect(
      within(claudeCard).queryAllByTitle('Same priority tier (weighted split)')
    ).toHaveLength(1)
    expect(
      within(claudeCard).queryByTitle('Failover to next priority tier')
    ).not.toBeInTheDocument()

    // Supplier badge wraps text in truncate span and exposes full title tooltip
    const supplierBadge = within(claudeCard).getByTitle(longSupplier)
    expect(supplierBadge.querySelector('span.truncate')).toHaveTextContent(
      longSupplier
    )

    // Vendor pill bar uses single-row horizontal scroll on narrow screens and wraps on md+
    const vendorBar = document.querySelector('[data-slot="vendor-filter-bar"]')
    expect(vendorBar).toHaveClass(
      'overflow-x-auto',
      'flex-nowrap',
      'md:flex-wrap'
    )
  })

  test('syncs filters to URL search params, seeds keyword from search.model, preserves type, and masks sensitive data in UI and test toasts', async () => {
    const routingParams: Array<Record<string, unknown> | undefined> = []
    const testDeferred: { resolve?: (val: unknown) => void } = {}
    const toggleDeferred: { resolve?: (val: unknown) => void } = {}

    vi.spyOn(api, 'get').mockImplementation(async (url, config) => {
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default', 'vip'] } }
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
                total_models: 1,
                active_models: 1,
                single_point_models: 1,
                disabled_only_models: 0,
              },
              items: [
                {
                  model: 'gpt-5.2',
                  enabled_count: 1,
                  total_count: 1,
                  single_point: true,
                  min_cost_multiplier: 0.5,
                  groups: ['vip'],
                  channels: [
                    {
                      id: 10,
                      name: 'Secret-Upstream-Channel',
                      tag: 'SecretSupplier',
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 100,
                      cost_multiplier: 0.5,
                      group: 'vip',
                      response_time: 500,
                      test_time: 1700000000,
                      pool_id: 1,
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
        return await new Promise((resolve) => {
          testDeferred.resolve = resolve
        })
      }
      return { data: { success: true, data: [] } }
    })
    const toastSuccess = vi.spyOn(toast, 'success')
    vi.spyOn(api, 'post').mockImplementation(async (url) => {
      if (url === '/api/channel/10/status') {
        return await new Promise((resolve) => {
          toggleDeferred.resolve = resolve
        })
      }
      return { data: { success: true, message: '' } }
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
        disabledOnly: false,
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
        initialEntries: [
          '/channels/?view=model-routing&model=gpt-5.2&type=%5B%2260%22%5D',
        ],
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

    // Seeded from search.model and passes type filter through
    const searchInput = await screen.findByPlaceholderText(
      'Filter by model, supplier, or channel...'
    )
    expect(searchInput).toHaveValue('gpt-5.2')
    await waitFor(() => {
      expect(routingParams.at(-1)).toMatchObject({
        keyword: 'gpt-5.2',
        type: 60,
      })
    })

    // Clearing keyword syncs back to URL and clears stale search.model while preserving type
    const user = userEvent.setup()
    await user.clear(searchInput)
    await waitFor(() => {
      expect(router.state.location.search).toMatchObject({
        type: ['60'],
      })
      expect(
        (router.state.location.search as Record<string, unknown>).filter
      ).toBeUndefined()
      expect(
        (router.state.location.search as Record<string, unknown>).model
      ).toBeUndefined()
    })

    // Privacy toggle masks channel/supplier/group and test toast without leaking raw names
    await user.click(screen.getByRole('button', { name: 'Hide' }))
    expect(
      screen.queryByText('Secret-Upstream-Channel')
    ).not.toBeInTheDocument()
    expect(screen.queryByText('SecretSupplier')).not.toBeInTheDocument()

    // Quick test shows spinner only on Test button while busy, and uses masked name in toast
    const testButton = screen.getByRole('button', { name: 'Test Model' })
    const disableButton = screen.getByRole('button', { name: 'Disable' })
    await user.click(testButton)
    expect(testButton).toHaveAttribute('aria-busy', 'true')
    expect(testButton.querySelector('.animate-spin')).not.toBeNull()
    expect(disableButton).toBeDisabled()
    expect(disableButton.querySelector('.animate-spin')).toBeNull()

    testDeferred.resolve?.({
      data: { success: true, message: '', data: { response_time: 120 } },
    })
    await waitFor(() => {
      expect(toastSuccess).toHaveBeenCalledWith(
        'Channel •••• model gpt-5.2 test succeeded',
        { description: 'Response time: 120 ms' }
      )
    })
    expect(testButton).toHaveAttribute('aria-busy', 'false')

    // Quick toggle shows spinner only on Disable button while busy
    await user.click(disableButton)
    expect(disableButton).toHaveAttribute('aria-busy', 'true')
    expect(disableButton.querySelector('.animate-spin')).not.toBeNull()
    expect(testButton).toBeDisabled()
    expect(testButton.querySelector('.animate-spin')).toBeNull()

    toggleDeferred.resolve?.({ data: { success: true, message: '' } })
    await waitFor(() => {
      expect(disableButton).toHaveAttribute('aria-busy', 'false')
    })
  })
})

describe('Channel badges, privacy, drag hints, and search schema edge cases', () => {
  test('ChannelGroupBadge renders a neutral masked StatusBadge without color hash leak when hidden', () => {
    const { container } = render(
      <ChannelGroupBadge group='vip-secret' sensitiveVisible={false} />
    )
    const badge = container.querySelector('[data-slot="status-badge"]')
    expect(badge).toHaveTextContent('••••')
    expect(badge).toHaveAttribute('title', '••••')
    expect(badge).toHaveClass('text-muted-foreground')
  })

  test('SupplierCostRangeBadge collapses distinct multipliers that round to identical formatted labels', async () => {
    const prevLang = i18n.language
    await i18n.changeLanguage('zh')
    try {
      render(<SupplierCostRangeBadge minCost={0.331} maxCost={0.334} />)
      expect(screen.getByText('3.3折')).toBeVisible()
      expect(screen.queryByText(/~/)).not.toBeInTheDocument()
    } finally {
      await i18n.changeLanguage(prevLang)
    }
  })

  test('DataTableRowActions masks channel name in direct test toast when sensitiveVisible is false', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/channel/test/77') {
        return {
          data: { success: true, message: '', data: { response_time: 90 } },
        }
      }
      return { data: { success: true, data: [] } }
    })
    const toastSuccess = vi.spyOn(toast, 'success')
    const ch = makeChannel({ id: 77, name: 'Confidential-Channel' })

    function HiddenRowActionsHarness() {
      const { setSensitiveVisible } = useChannels()
      return (
        <TooltipProvider>
          <button type='button' onClick={() => setSensitiveVisible(false)}>
            Mask
          </button>
          <DataTableRowActions row={{ original: ch }} />
        </TooltipProvider>
      )
    }

    render(
      <QueryClientProvider client={new QueryClient()}>
        <ChannelsProvider>
          <HiddenRowActionsHarness />
        </ChannelsProvider>
      </QueryClientProvider>
    )

    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: 'Mask' }))
    await user.click(screen.getByRole('button', { name: 'Test Connection' }))

    await waitFor(() => {
      expect(toastSuccess).toHaveBeenCalledWith('Channel •••• test succeeded', {
        description: 'Response time: 90 ms',
      })
    })
  })

  test('drag-mode hint directs users to Table or Card view instead of stale tag-grouping copy', () => {
    render(
      <TooltipProvider>
        <ChannelPriorityContext.Provider
          value={{ reason: 'tag', start: () => {}, keyDown: () => {} }}
        >
          <ChannelPriorityHandle id={1} />
          <ChannelPriorityModeToggle
            active={false}
            viewMode='table'
            reason='tag'
            onChange={() => {}}
          />
        </ChannelPriorityContext.Provider>
      </TooltipProvider>
    )

    expect(
      screen.getByRole('button', {
        name: 'Switch to Table or Card view to drag channels',
      })
    ).toBeDisabled()
  })

  test('channels route search schema clamps pageSize to 1..100 and parses disabledOnly', () => {
    const schema = ChannelsRoute.options.validateSearch as {
      parse: (input: unknown) => Record<string, unknown>
    }
    expect(schema.parse({ pageSize: 500 }).pageSize).toBe(100)
    expect(schema.parse({ pageSize: 0 }).pageSize).toBe(1)
    expect(schema.parse({ pageSize: -20 }).pageSize).toBe(1)
    expect(schema.parse({ pageSize: 40 }).pageSize).toBe(40)
    expect(schema.parse({}).pageSize).toBeUndefined()
    expect(schema.parse({ disabledOnly: true }).disabledOnly).toBe(true)
  })
})
