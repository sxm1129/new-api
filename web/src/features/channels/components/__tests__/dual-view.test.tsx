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
  getRouteApi,
  RouterProvider,
} from '@tanstack/react-router'
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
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
import {
  channelsQueryKeys,
  channelFieldWriter,
  handleDisableChannel,
  handleTestChannel,
  handleUpdateChannelField,
} from '../../lib'
import { aggregateChannelsByTag } from '../../lib/channel-utils'
import type { Channel, GetModelRoutingParams } from '../../types'
import { SupplierCostRangeBadge } from '../channel-cost-badge'
import { ChannelGroupBadge } from '../channel-group-badge'
import { ChannelModelsPreview } from '../channel-models-preview'
import { ChannelPriorityContext } from '../channel-priority-context'
import {
  ChannelPriorityHandle,
  ChannelPriorityModeToggle,
} from '../channel-priority-controls'
import {
  ChannelProtocolTag,
  TaskPluginChannelBadge,
} from '../channel-type-badge'
import { BalanceCell, PriorityCell, WeightCell } from '../channels-columns'
import { ChannelsPrimaryButtons } from '../channels-primary-buttons'
import { ChannelsProvider, useChannels } from '../channels-provider'
import { ChannelsTable } from '../channels-table'
import { DataTableRowActions } from '../data-table-row-actions'
import { DataTableTagRowActions } from '../data-table-tag-row-actions'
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

    // 1280px laptop density: row defers flex-nowrap to xl breakpoint and uses compact 96px balance min-width
    const rowTitle = screen.getByText('多Key渠道')
    const flexRow = rowTitle.closest('.xl\\:flex-nowrap')
    expect(flexRow).not.toBeNull()
    expect(flexRow?.querySelector('.min-w-\\[96px\\]')).not.toBeNull()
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

    // Model header AND the single-channel serving pool (pool2) display Single-Point badge, while redundant pool1 does not
    expect(within(claudeCard).getAllByText('Single-Point')).toHaveLength(2)
    expect(within(pool2).getByText('Single-Point')).toBeVisible()
    expect(within(pool1).queryByText('Single-Point')).not.toBeInTheDocument()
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

  test('keeps exact model and type in the URL but keeps free text private, and masks sensitive data in UI and test toasts', async () => {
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

    // Exact search.model passes model param + renders removable chip while preserving type filter
    const clearModelChip = await screen.findByRole('button', {
      name: 'Clear model filter: gpt-5.2',
    })
    expect(clearModelChip).toHaveTextContent('Model:gpt-5.2')
    await waitFor(() => {
      expect(routingParams.at(-1)).toMatchObject({
        model: 'gpt-5.2',
        type: 60,
      })
    })

    // Removing the exact-model chip clears search.model while preserving type
    const user = userEvent.setup()
    await user.click(clearModelChip)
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
    const keyword = 'private-marker'
    await user.type(
      screen.getByPlaceholderText('Filter by model, supplier, or channel...'),
      keyword
    )
    await waitFor(() => {
      expect(api.post).toHaveBeenCalledWith(
        '/api/channel/model-routing',
        { keyword },
        expect.objectContaining({
          params: expect.objectContaining({ type: 60 }),
        })
      )
    })
    expect(router.state.location.href).not.toContain(keyword)
    expect(JSON.stringify(vi.mocked(api.get).mock.calls)).not.toContain(keyword)
    expect(
      JSON.stringify(
        client
          .getQueryCache()
          .getAll()
          .map((q) => q.queryKey)
      )
    ).not.toContain(keyword)
  })

  test('never draws failover arrows into or between disabled channels in single-pool and disabled-only cards', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default'] } }
      }
      if (url === '/api/channel/model-routing') {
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
                  total_count: 3,
                  single_point: true,
                  min_cost_multiplier: 0.5,
                  groups: ['default'],
                  channels: [
                    {
                      id: 1,
                      name: 'Active-Primary',
                      tag: 'SupplierA',
                      type: 1,
                      status: 1,
                      priority: 700,
                      weight: 100,
                      cost_multiplier: 0.5,
                      group: 'default',
                      response_time: 200,
                      test_time: 1700000000,
                      pool_id: 1,
                      tier_rank: 1,
                      tier_role: 'primary',
                      estimated_share: 1,
                    },
                    {
                      id: 2,
                      name: 'Manual-Disabled-A',
                      tag: 'SupplierB',
                      type: 1,
                      status: 2,
                      priority: 600,
                      weight: 50,
                      cost_multiplier: 0.8,
                      group: 'default',
                      response_time: 0,
                      test_time: 0,
                      pool_id: 0,
                      tier_rank: 0,
                      tier_role: 'disabled',
                      estimated_share: 0,
                    },
                    {
                      id: 3,
                      name: 'Auto-Disabled-B',
                      tag: 'SupplierC',
                      type: 1,
                      status: 3,
                      priority: 500,
                      weight: 0,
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
                  model: 'deepseek-r1',
                  enabled_count: 0,
                  total_count: 2,
                  min_cost_multiplier: 0,
                  groups: ['default'],
                  channels: [
                    {
                      id: 4,
                      name: 'Offline-1',
                      tag: 'SupplierD',
                      type: 1,
                      status: 2,
                      priority: 500,
                      weight: 0,
                      cost_multiplier: 1,
                      group: 'default',
                      response_time: 0,
                      test_time: 0,
                      pool_id: 0,
                      tier_rank: 0,
                      tier_role: 'disabled',
                      estimated_share: 0,
                    },
                    {
                      id: 5,
                      name: 'Offline-2',
                      tag: 'SupplierE',
                      type: 1,
                      status: 3,
                      priority: 400,
                      weight: 0,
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

    const gptCard = (await screen.findByText('gpt-5.2')).closest('section')
    const deepseekCard = screen.getByText('deepseek-r1').closest('section')
    if (!gptCard || !deepseekCard) {
      throw new Error('Expected model routing card sections')
    }

    // Mixed single-pool card puts disabled nodes in dashed disabled container with zero failover/split connectors
    const gptDisabledPool = gptCard.querySelector<HTMLElement>(
      '[data-routing-pool="disabled"]'
    )
    expect(gptDisabledPool).not.toBeNull()
    if (!gptDisabledPool) {
      throw new Error('Expected disabled pool container on gpt-5.2')
    }
    expect(within(gptDisabledPool).getByText('Manual-Disabled-A')).toBeVisible()
    expect(within(gptDisabledPool).getByText('Auto-Disabled-B')).toBeVisible()
    expect(
      within(gptCard).queryByTitle('Failover to next priority tier')
    ).not.toBeInTheDocument()
    expect(
      within(gptCard).queryByTitle('Same priority tier (weighted split)')
    ).not.toBeInTheDocument()

    // Disabled-only card also has zero failover/split connectors
    const deepseekDisabledPool = deepseekCard.querySelector<HTMLElement>(
      '[data-routing-pool="disabled"]'
    )
    expect(deepseekDisabledPool).not.toBeNull()
    if (!deepseekDisabledPool) {
      throw new Error('Expected disabled pool container on deepseek-r1')
    }
    expect(within(deepseekDisabledPool).getByText('Offline-1')).toBeVisible()
    expect(within(deepseekDisabledPool).getByText('Offline-2')).toBeVisible()
    expect(
      within(deepseekCard).queryByTitle('Failover to next priority tier')
    ).not.toBeInTheDocument()
  })

  test('renders bridge channel across selective pool_group pools without React key collision, displays strategy and weight badges, and removes visible type filter chip', async () => {
    const consoleErrorSpy = vi.spyOn(console, 'error')
    const routingParams: Array<Record<string, unknown> | undefined> = []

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
              strategy: 'cost_first',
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
                  single_point: true,
                  single_point_groups: ['vip'],
                  min_cost_multiplier: 0.4,
                  groups: ['default', 'vip'],
                  channels: [
                    {
                      id: 99,
                      name: 'Bridge-MultiGroup',
                      tag: 'BridgeSupplier',
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 100,
                      cost_multiplier: 0.4,
                      group: 'default,vip',
                      response_time: 300,
                      test_time: 1700000000,
                      pool_id: 1,
                      pool_group: 'default',
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.68,
                    },
                    {
                      id: 100,
                      name: 'Default-Only-Backup',
                      tag: 'DefaultSupplier',
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 47,
                      cost_multiplier: 0.5,
                      group: 'default',
                      response_time: 350,
                      test_time: 1700000000,
                      pool_id: 1,
                      pool_group: 'default',
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.32,
                    },
                    {
                      id: 99,
                      name: 'Bridge-MultiGroup',
                      tag: 'BridgeSupplier',
                      type: 60,
                      status: 1,
                      priority: 700,
                      weight: 100,
                      cost_multiplier: 0.4,
                      group: 'default,vip',
                      response_time: 300,
                      test_time: 1700000000,
                      pool_id: 2,
                      pool_group: 'vip',
                      tier_rank: 1,
                      tier_role: 'primary',
                      estimated_share: 1,
                    },
                  ],
                },
                {
                  model: 'gpt-5.2',
                  enabled_count: 1,
                  total_count: 1,
                  single_point: true,
                  min_cost_multiplier: 1,
                  groups: ['default'],
                  channels: [
                    {
                      id: 101,
                      name: 'Zero-Weight-Node',
                      tag: 'OpenAISupplier',
                      type: 60,
                      status: 1,
                      priority: 500,
                      weight: 0,
                      cost_multiplier: 1,
                      group: '',
                      response_time: 210,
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
        initialEntries: [
          '/channels/?view=model-routing&type=%5B%2260%22%5D&vendor=Anthropic',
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

    expect(await screen.findByText('claude-opus-4.8')).toBeVisible()

    // No duplicate React key warnings despite bridge channel id=99 appearing in pool 1 and pool 2
    const duplicateKeyErrors = consoleErrorSpy.mock.calls.filter((args) =>
      args.some(
        (arg) =>
          typeof arg === 'string' &&
          arg.includes('Encountered two children with the same key')
      )
    )
    expect(duplicateKeyErrors).toHaveLength(0)

    // Global strategy badge and vendor-scoped cue are rendered
    const strategyBadge = document.querySelector(
      '[data-slot="routing-strategy-badge"]'
    )
    expect(strategyBadge).toHaveTextContent('Routing Strategy:')
    expect(strategyBadge).toHaveTextContent('Cost First')
    expect(
      document.querySelector('[data-slot="vendor-scope-indicator"]')
    ).toHaveTextContent('Filtered by vendor: Claude (1)')

    // Explicit weights stay visible in both editable and read-only views.
    const claudeCard = screen.getByText('claude-opus-4.8').closest('section')
    if (!claudeCard) {
      throw new Error('Expected claude model routing section')
    }
    expect(within(claudeCard).getAllByText('W100')).toHaveLength(2)
    expect(within(claudeCard).getByText('W47')).toBeVisible()

    // Pool headers use pool_group ('default' -> Public Plaza on pool 1, 'vip' on pool 2)
    const pool1 = claudeCard.querySelector('[data-routing-pool="1"]')
    const pool2 = claudeCard.querySelector('[data-routing-pool="2"]')
    if (!pool1 || !pool2) {
      throw new Error('Expected pool 1 and pool 2 containers')
    }
    expect(pool1.firstElementChild).toHaveTextContent('Public Plaza')
    expect(pool1.firstElementChild).not.toHaveTextContent('vip')
    expect(pool2.firstElementChild).toHaveTextContent('vip')
    expect(pool2.firstElementChild).toHaveTextContent('Single-Point')

    // Visible type filter chip removes phantom type filter in 1 click
    const user = userEvent.setup()
    const clearTypeChip = screen.getByRole('button', {
      name: 'Clear type filter: New API',
    })
    expect(clearTypeChip).toHaveTextContent('Type: New API')
    await user.click(clearTypeChip)
    await waitFor(() => {
      expect(routingParams.at(-1)?.type).toBeUndefined()
      expect(
        (router.state.location.search as Record<string, unknown>).type
      ).toBeUndefined()
    })

    // Switching to All Vendors reveals gpt-5.2 (weight=0 renders clickable W0 for writers) and clears vendor scope indicator
    await user.click(screen.getByRole('button', { name: /All Vendors/ }))
    expect(await screen.findByText('gpt-5.2')).toBeVisible()
    expect(
      screen.getByRole('button', { name: 'Edit weight (current: 0)' })
    ).toHaveTextContent('W0')
    expect(screen.getByText('No group')).toBeVisible()
    await act(async () => {
      useAuthStore.getState().auth.setUser({
        id: 2,
        username: 'reader',
        display_name: 'Reader',
        role: 10,
        group: 'default',
      })
    })
    expect(screen.getByText('W0')).toBeVisible()
    expect(
      screen.queryByRole('button', { name: 'Edit weight (current: 0)' })
    ).toBeNull()

    expect(
      document.querySelector('[data-slot="vendor-scope-indicator"]')
    ).toBeNull()
  })

  test('guards handleEditChannel against out-of-order responses, renders ErrorState with retry on API failure, and supports inline priority quick-edit', async () => {
    let shouldFailRouting = true
    const channel10Deferred: { resolve?: (val: unknown) => void } = {}
    const channel11Deferred: { resolve?: (val: unknown) => void } = {}

    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default'] } }
      }
      if (url === '/api/channel/model-routing') {
        if (shouldFailRouting) {
          throw new Error('Network unavailable')
        }
        return {
          data: {
            success: true,
            data: {
              summary: {
                total_models: 1,
                active_models: 1,
                single_point_models: 0,
                disabled_only_models: 0,
              },
              items: [
                {
                  model: 'claude-opus-4.8',
                  enabled_count: 2,
                  total_count: 2,
                  min_cost_multiplier: 0.4,
                  groups: ['default'],
                  channels: [
                    {
                      id: 10,
                      name: 'Channel-A',
                      tag: 'SupplierA',
                      type: 60,
                      status: 1,
                      priority: 650,
                      weight: 100,
                      cost_multiplier: 0.4,
                      group: 'default',
                      response_time: 300,
                      test_time: 1700000000,
                      pool_id: 1,
                      tier_rank: 1,
                      tier_role: 'co_primary',
                      estimated_share: 0.5,
                    },
                    {
                      id: 11,
                      name: 'Channel-B',
                      tag: 'SupplierB',
                      type: 60,
                      status: 1,
                      priority: 650,
                      weight: 100,
                      cost_multiplier: 0.4,
                      group: 'default',
                      response_time: 320,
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
      if (url === '/api/channel/10') {
        return await new Promise((resolve) => {
          channel10Deferred.resolve = resolve
        })
      }
      if (url === '/api/channel/11') {
        return await new Promise((resolve) => {
          channel11Deferred.resolve = resolve
        })
      }
      return { data: { success: true, data: [] } }
    })

    const putSpy = vi
      .spyOn(api, 'put')
      .mockResolvedValue({ data: { success: true, message: '' } })

    function RoutingStateProbe() {
      const { currentRow, open } = useChannels()
      return (
        <output data-testid='edit-target'>
          {open ?? 'closed'}:{currentRow?.id ?? 'none'}
        </output>
      )
    }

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
          <RoutingStateProbe />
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

    // Initial failure renders ErrorState instead of misleading "No matching models"
    expect(
      await screen.findByText('Failed to load model routing')
    ).toBeVisible()
    expect(screen.queryByText('No matching models')).not.toBeInTheDocument()

    const user = userEvent.setup()
    shouldFailRouting = false
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByText('Channel-A')).toBeVisible()

    // Click Edit on Channel-A, then immediately click Edit on Channel-B before A resolves
    const editButtons = screen.getAllByRole('button', { name: 'Edit' })
    await user.click(editButtons[0])
    expect(editButtons[0]).toHaveAttribute('aria-busy', 'true')
    expect(editButtons[0]).toBeDisabled()

    await user.click(editButtons[1])
    expect(editButtons[1]).toHaveAttribute('aria-busy', 'true')

    // Channel-B resolves first, then stale Channel-A resolves later
    channel11Deferred.resolve?.({
      data: { success: true, data: makeChannel({ id: 11, name: 'Channel-B' }) },
    })
    await waitFor(() => {
      expect(screen.getByTestId('edit-target')).toHaveTextContent(
        'update-channel:11'
      )
    })

    channel10Deferred.resolve?.({
      data: { success: true, data: makeChannel({ id: 10, name: 'Channel-A' }) },
    })
    await waitFor(() => {
      expect(editButtons[1]).toHaveAttribute('aria-busy', 'false')
    })
    expect(screen.getByTestId('edit-target')).toHaveTextContent(
      'update-channel:11'
    )

    // Inline priority quick-edit updates priority in 1 step via PUT /api/channel/
    const priorityTriggers = screen.getAllByRole('button', {
      name: 'Edit priority (current: 650)',
    })
    await user.click(priorityTriggers[0])
    const priorityInput = await screen.findByLabelText('Priority')
    await user.clear(priorityInput)
    await user.type(priorityInput, '800')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith(
        '/api/channel/',
        { id: 10, priority: 800 },
        expect.anything()
      )
    })
  })

  test('syncs channel-status-filter localStorage on reset, auto-expands Page 2 search results in Supplier Tree, hides View options in Tree mode, and supports 1-click cross-view drill-downs', async () => {
    localStorage.setItem('channel-status-filter', 'disabled')
    const listCalls: Array<{ url: string; params?: Record<string, unknown> }> =
      []

    vi.spyOn(api, 'get').mockImplementation(async (url, config) => {
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default'] } }
      }
      if (url === '/api/channel/model-routing') {
        const params = config?.params as GetModelRoutingParams | undefined
        const disabled = params?.status === 'disabled'
        return {
          data: {
            success: true,
            data: {
              summary: {
                total_models: 1,
                active_models: 1,
                single_point_models: 0,
                disabled_only_models: 0,
              },
              items: [
                {
                  model: 'claude-opus-4.8',
                  enabled_count: 2,
                  total_count: 3,
                  single_point: false,
                  min_cost_multiplier: 0.5,
                  groups: ['default'],
                  channels: (disabled ? [1, 2] : [1]).map((pool) => ({
                    id: 10,
                    name: 'Acme-Claude',
                    tag: 'AcmeCloud',
                    type: 60,
                    status: disabled ? 2 : 1,
                    priority: 700,
                    weight: 100,
                    cost_multiplier: 0.5,
                    group: 'default',
                    response_time: 250,
                    test_time: 1700000000,
                    pool_id: pool,
                    tier_rank: disabled ? 0 : 1,
                    tier_role: 'primary',
                    estimated_share: 1,
                  })),
                },
              ],
            },
          },
        }
      }
      return { data: { success: true, data: [] } }
    })
    vi.spyOn(api, 'post').mockImplementation(async (url, body, config) => {
      if (url === '/api/channel/search') {
        expect(body).toEqual({ keyword: 'AcmeCloud' })
        const params = config?.params as Record<string, unknown> | undefined
        listCalls.push({ url, params })
        const page = Number(params?.p ?? 1)
        const items =
          page === 2
            ? [
                makeChannel({
                  id: 22,
                  name: 'Page2-Channel',
                  tag: 'Page2Supplier',
                  models: 'gpt-5.2',
                }),
              ]
            : [
                makeChannel({
                  id: 10,
                  name: 'Acme-Claude',
                  tag: 'AcmeCloud',
                  models: 'claude-opus-4.8',
                }),
              ]
        return {
          data: {
            success: true,
            data: {
              items,
              total: 25,
              page,
              page_size: 20,
            },
          },
        }
      }
      return { data: { success: true, data: [] } }
    })

    const channelsRouteApi = getRouteApi('/_authenticated/channels/')
    const history = createMemoryHistory({
      initialEntries: [
        '/channels/?view=model-routing&status=%5B%22disabled%22%5D&type=%5B%2260%22%5D',
      ],
    })
    const root = createRootRoute()
    const authenticated = createRoute({
      getParentRoute: () => root,
      id: '_authenticated',
    })
    const channelsRoute = createRoute({
      getParentRoute: () => authenticated,
      path: '/channels/',
      validateSearch: ChannelsRoute.options.validateSearch,
      component: function DualViewHarness() {
        const search = channelsRouteApi.useSearch()
        return (
          <TooltipProvider>
            <ChannelsProvider>
              <ChannelsPrimaryButtons />
              {search.view === 'model-routing' ? (
                <ModelRoutingView />
              ) : (
                <ChannelsTable />
              )}
            </ChannelsProvider>
          </TooltipProvider>
        )
      },
    })
    const router = createRouter({
      routeTree: root.addChildren([authenticated.addChildren([channelsRoute])]),
      history,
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
    expect(
      screen.getByText('2 enabled in total, showing 1 disabled')
    ).toBeVisible()
    expect(screen.queryByText('2 routes')).not.toBeInTheDocument()
    const user = userEvent.setup()

    // Clicking Total Models resets status + type AND clears stale localStorage['channel-status-filter']
    await user.click(screen.getByRole('button', { name: /Total Models/ }))
    await waitFor(() => {
      expect(localStorage.getItem('channel-status-filter')).toBeNull()
      expect(
        (router.state.location.search as Record<string, unknown>).type
      ).toBeUndefined()
    })

    // 1-click drill-down on supplier tag switches to By Supplier filtered to AcmeCloud without resurrecting stale status='disabled'
    await user.click(screen.getByRole('button', { name: 'AcmeCloud' }))
    expect(await screen.findByText('Acme-Claude')).toBeVisible()
    expect(router.state.location.search).toMatchObject({
      view: 'provider',
    })
    expect(router.state.location.href).not.toContain('AcmeCloud')
    expect(listCalls.at(-1)?.params?.status).toBeUndefined()

    // In Supplier Tree mode, table column View dropdown is hidden
    expect(
      screen.queryByRole('button', { name: 'View' })
    ).not.toBeInTheDocument()

    // Navigating to Page 2 while search is active auto-expands Page 2 suppliers
    await act(async () => {
      history.push('/channels/?view=provider&page=2')
      await router.load()
    })
    expect(await screen.findByText('Page2-Channel')).toBeVisible()
    expect(
      screen.getByRole('button', { name: /Page2Supplier/ })
    ).toHaveAttribute('aria-expanded', 'true')

    // 1-click drill-down on model chip switches back to By Model Routing with exact model param and resets flags
    await user.click(screen.getByRole('button', { name: 'gpt-5.2' }))
    await waitFor(() => {
      expect(router.state.location.search).toMatchObject({
        view: 'model-routing',
        model: 'gpt-5.2',
        singlePointOnly: false,
        disabledOnly: false,
      })
      expect(
        (router.state.location.search as Record<string, unknown>).filter
      ).toBeUndefined()
    })
    await act(async () => {
      history.back()
      await router.load()
    })
    expect(await screen.findByText('Page2-Channel')).toBeVisible()
    for (const model of ['gpt', 'GpT-5.2', ' gpt ', 'a%_!']) {
      await act(async () => {
        history.push(
          `/channels/?view=provider&page=2&type=%5B%2260%22%5D&status=%5B%22disabled%22%5D&model=${encodeURIComponent(model)}`
        )
        await router.load()
      })
      await user.click(screen.getByText('By Model Routing'))
      await waitFor(() => {
        expect(router.state.location.search).toMatchObject({
          view: 'model-routing',
        })
        expect(router.state.location.search).not.toHaveProperty('model')
        expect(router.state.location.search).not.toHaveProperty('page')
      })
      await user.click(screen.getByRole('button', { name: /Total Models/ }))
      await waitFor(() => {
        expect(router.state.location.search).not.toHaveProperty('type')
        expect(router.state.location.search).not.toHaveProperty('status')
      })
      await user.click(screen.getByText('By Supplier'))
      await waitFor(() => {
        expect(router.state.location.search).toMatchObject({
          view: 'provider',
          type: ['60'],
          status: ['disabled'],
          model,
        })
        expect(router.state.location.search).not.toHaveProperty('page')
      })
    }
  })
})

describe('Channel badges, privacy, drag hints, and search schema edge cases', () => {
  test('channel test failures never forward vendor text or unrecognized codes to toasts and silent details', async () => {
    const failure = {
      success: false,
      message: 'private-marker',
      error_code: 'private-marker',
    }
    vi.spyOn(api, 'get')
      .mockResolvedValueOnce({ data: failure })
      .mockRejectedValueOnce({ response: { data: failure } })
      .mockResolvedValueOnce({
        data: { ...failure, error_code: 'model_price_error' },
      })
    const toastError = vi.spyOn(toast, 'error')
    const complete = vi.fn()
    await handleTestChannel(77, {}, complete)
    await handleTestChannel(77, { silent: true }, complete)
    await handleTestChannel(77, { silent: true }, complete)
    expect(toastError).toHaveBeenCalledTimes(1)
    expect(JSON.stringify(toastError.mock.calls)).not.toContain(
      'private-marker'
    )
    expect(complete).toHaveBeenCalledTimes(3)
    expect(JSON.stringify(complete.mock.calls)).not.toContain('private-marker')
    expect(complete).toHaveBeenLastCalledWith(
      false,
      undefined,
      expect.any(String),
      'model_price_error'
    )
  })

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

  test('renders Partial Outage badge with affected groups tooltip, surfaces single_point_groups tooltip, enforces priority/weight bounds, and lifts bridge channel busy state across dual pools', async () => {
    const testDeferred: { resolve?: (val: unknown) => void } = {}
    const routingParams: Array<Record<string, unknown> | undefined> = []
    localStorage.setItem('channel-status-filter', 'enabled')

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
                total_models: 2,
                active_models: 2,
                single_point_models: 1,
                disabled_only_models: 0,
                partial_outage_models: 1,
              },
              items: [
                {
                  model: 'claude-opus-4.8',
                  enabled_count: 2,
                  total_count: 3,
                  unavailable_groups: ['vip'],
                  min_cost_multiplier: 0.5,
                  groups: ['default', 'vip'],
                  channels: [
                    {
                      id: 10,
                      name: 'Bridge-Channel',
                      tag: 'Acme',
                      type: 60,
                      status: 1,
                      priority: 500,
                      weight: 0,
                      cost_multiplier: 0.5,
                      group: 'default,vip',
                      response_time: 200,
                      test_time: 1700000000,
                      pool_id: 1,
                      pool_group: 'default',
                      tier_rank: 1,
                      tier_role: 'primary',
                      estimated_share: 1,
                    },
                    {
                      id: 10,
                      name: 'Bridge-Channel',
                      tag: 'Acme',
                      type: 60,
                      status: 1,
                      priority: 500,
                      weight: 0,
                      cost_multiplier: 0.5,
                      group: 'default,vip',
                      response_time: 200,
                      test_time: 1700000000,
                      pool_id: 2,
                      pool_group: 'vip',
                      tier_rank: 1,
                      tier_role: 'primary',
                      estimated_share: 1,
                    },
                  ],
                },
                {
                  model: 'gpt-5.2',
                  enabled_count: 2,
                  total_count: 2,
                  single_point: true,
                  single_point_groups: ['vip'],
                  min_cost_multiplier: 0.4,
                  groups: ['default', 'vip'],
                  channels: [
                    {
                      id: 20,
                      name: 'SinglePoint-Ch',
                      tag: 'Beta',
                      type: 60,
                      status: 1,
                      priority: 400,
                      weight: 50,
                      cost_multiplier: 0.4,
                      group: 'vip',
                      response_time: 150,
                      test_time: 1700000000,
                      pool_id: 1,
                      pool_group: 'vip',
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
    const putSpy = vi
      .spyOn(api, 'put')
      .mockResolvedValue({ data: { success: true, message: '' } })

    const root = createRootRoute()
    const authenticated = createRoute({
      getParentRoute: () => root,
      id: '_authenticated',
    })
    const channelsRoute = createRoute({
      getParentRoute: () => authenticated,
      path: '/channels/',
      validateSearch: ChannelsRoute.options.validateSearch,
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

    // Partial Outage badge replaces green "2 routes" when unavailable_groups is non-empty
    const partialOutageBadge = await screen.findByText('Partial Outage')
    expect(partialOutageBadge).toBeVisible()
    expect(screen.queryByText('2 routes')).not.toBeInTheDocument()

    // ModelRoutingView honors stored channel-status-filter when search.status is undefined
    expect(routingParams.at(-1)).toMatchObject({ status: 'enabled' })

    const user = userEvent.setup()

    // Hovering Partial Outage reveals affected group tooltip
    await user.hover(partialOutageBadge)
    expect(
      await screen.findByText('Unavailable in groups: vip')
    ).toBeInTheDocument()
    await user.unhover(partialOutageBadge)

    // Hovering Single-Point on gpt-5.2 reveals single_point_groups tooltip
    const gptSection = screen.getByText('gpt-5.2').closest('section')
    if (!gptSection) {
      throw new Error('Expected gpt-5.2 section to exist')
    }
    const cardSinglePoint = within(gptSection).getByText('Single-Point')
    await user.hover(cardSinglePoint)
    expect(
      await screen.findByText('Single-point in groups: vip')
    ).toBeInTheDocument()
    await user.unhover(cardSinglePoint)

    // Bare channel-name button carries focus-visible ring classes
    const bridgeNameButtons = screen.getAllByRole('button', {
      name: 'Bridge-Channel',
    })
    expect(bridgeNameButtons[0]).toHaveClass(
      'focus-visible:ring-2',
      'focus-visible:ring-ring'
    )

    // Priority upper bound rejects > 999999
    const priorityButtons = screen.getAllByRole('button', {
      name: 'Edit priority (current: 500)',
    })
    await user.click(priorityButtons[0])
    const priorityInput = await screen.findByLabelText('Priority')
    expect(priorityInput).toHaveAttribute('max', '999999')
    await user.clear(priorityInput)
    await user.type(priorityInput, '1000000')
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
    await user.keyboard('{Escape}')

    // Inline weight quick-edit is clickable when weight === 0, bounded 0..999999, and saves
    const weightButtons = screen.getAllByRole('button', {
      name: 'Edit weight (current: 0)',
    })
    await user.click(weightButtons[0])
    const weightInput = await screen.findByLabelText('Weight')
    expect(weightInput).toHaveAttribute('min', '0')
    expect(weightInput).toHaveAttribute('max', '999999')
    await user.clear(weightInput)
    await user.type(weightInput, '1000000')
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
    await user.clear(weightInput)
    await user.type(weightInput, '25')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith(
        '/api/channel/',
        { id: 10, weight: 25 },
        expect.anything()
      )
    })

    // Lifted busy state: clicking Test on bridge channel in pool 1 disables pool 2's controls too
    const bridgeTestButtons = screen
      .getAllByRole('button', { name: 'Test Model' })
      .slice(0, 2)
    await user.click(bridgeTestButtons[0])
    expect(bridgeTestButtons[0]).toBeDisabled()
    expect(bridgeTestButtons[1]).toBeDisabled()

    testDeferred.resolve?.({
      data: { success: true, message: '', data: { response_time: 100 } },
    })
    await waitFor(() => {
      expect(bridgeTestButtons[0]).not.toBeDisabled()
      expect(bridgeTestButtons[1]).not.toBeDisabled()
    })
  })

  test('masks tag toasts in DataTableTagRowActions, disables and neutralizes BalanceCell when hidden, localizes plugin names and field labels, and adds focus-visible ring on ChannelModelsPreview button', async () => {
    const postSpy = vi
      .spyOn(api, 'post')
      .mockResolvedValue({ data: { success: true, message: '' } })
    const putSpy = vi
      .spyOn(api, 'put')
      .mockResolvedValue({ data: { success: true, message: '' } })
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/task_plugin_options') {
        return {
          data: {
            success: true,
            data: [
              {
                key: 'demo-plugin',
                name: 'Demo Plugin',
                name_i18n: { zh: '示例插件' },
                models: [],
                task: true,
                provider: true,
              },
            ],
          },
        }
      }
      return { data: { success: true, data: [] } }
    })
    const toastSuccess = vi.spyOn(toast, 'success')
    const ch = makeChannel({
      id: 88,
      type: 1,
      tag: 'SecretVendor',
      balance: 250,
    })

    function PrivacyHarness() {
      const { setSensitiveVisible } = useChannels()
      return (
        <TooltipProvider>
          <button type='button' onClick={() => setSensitiveVisible(false)}>
            HideAll
          </button>
          <DataTableTagRowActions
            row={{ original: { ...ch, tag: 'SecretVendor' } }}
          />
          <BalanceCell channel={ch} />
          <ChannelModelsPreview
            models={['m1', 'm2', 'm3', 'm4']}
            onModelClick={() => {}}
          />
          <TaskPluginChannelBadge pluginKey='demo-plugin' />
          <ChannelProtocolTag type={61} pluginKey='demo-plugin' />
        </TooltipProvider>
      )
    }

    const prevLang = i18n.language
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })

    render(
      <QueryClientProvider client={client}>
        <ChannelsProvider>
          <PrivacyHarness />
        </ChannelsProvider>
      </QueryClientProvider>
    )

    const user = userEvent.setup()

    // Mask sensitive data
    await user.click(screen.getByRole('button', { name: 'HideAll' }))

    // BalanceCell neutralizes variant and ignores clicks when hidden
    const maskedBadges = screen.getAllByText('••••')
    expect(maskedBadges.length).toBeGreaterThanOrEqual(2)
    await user.click(maskedBadges[1])
    expect(getSpy).not.toHaveBeenCalledWith(
      '/api/channel/update_balance/88',
      expect.anything()
    )
    expect(
      maskedBadges[1].closest('[data-slot="tooltip-trigger"]')
    ).toHaveClass('text-muted-foreground')

    // DataTableTagRowActions masks tag name in Enable All toast
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByText('Enable All'))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        '/api/channel/tag/enabled',
        { tag: 'SecretVendor' },
        expect.anything()
      )
      expect(toastSuccess).toHaveBeenCalledWith(
        'Enabled all channels with tag: ••••'
      )
    })

    // ChannelModelsPreview popover model item button has focus-visible ring
    await user.click(screen.getByRole('button', { name: '+1 more' }))
    const popoverModelBtn = await screen.findByRole('button', { name: 'm4' })
    expect(popoverModelBtn).toHaveClass(
      'focus-visible:ring-2',
      'focus-visible:ring-ring'
    )
    await user.keyboard('{Escape}')

    // i18n: localizedPluginName in zhCN & translated fieldLabel in handleUpdateChannelField
    i18n.addResourceBundle(
      'zhCN',
      'translation',
      {
        Priority: '优先级',
        '{{field}} updated to {{value}}': '{{field}}已更新为 {{value}}',
      },
      true,
      true
    )
    await i18n.changeLanguage('zhCN')
    try {
      expect((await screen.findAllByText('示例插件')).length).toBe(2)

      toastSuccess.mockClear()
      await handleUpdateChannelField(88, 'priority', 123, client)
      expect(putSpy).toHaveBeenCalledWith(
        '/api/channel/',
        { id: 88, priority: 123 },
        expect.anything()
      )
      expect(toastSuccess).toHaveBeenCalledWith('优先级已更新为 123')
    } finally {
      await i18n.changeLanguage(prevLang)
    }
  })

  test('ChannelsTable auto-expands Supplier Tree when status filter is active without search text', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default'] } }
      }
      if (url === '/api/channel') {
        return {
          data: {
            success: true,
            data: {
              items: [
                makeChannel({
                  id: 31,
                  name: 'Disabled-Node',
                  tag: 'DisabledSupplier',
                  status: CHANNEL_STATUS.MANUAL_DISABLED,
                }),
              ],
              total: 1,
              page: 1,
              page_size: 20,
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
      validateSearch: ChannelsRoute.options.validateSearch,
      component: () => (
        <TooltipProvider>
          <ChannelsProvider>
            <ChannelsTable />
          </ChannelsProvider>
        </TooltipProvider>
      ),
    })
    const router = createRouter({
      routeTree: root.addChildren([authenticated.addChildren([channelsRoute])]),
      history: createMemoryHistory({
        initialEntries: [
          '/channels/?view=provider&status=%5B%22disabled%22%5D',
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

    expect(await screen.findByText('Disabled-Node')).toBeVisible()
    expect(
      screen.getByRole('button', { name: /DisabledSupplier/ })
    ).toHaveAttribute('aria-expanded', 'true')
  })
})

test('weight spinner supports keyboard commit, cancellation and failed writes', async () => {
  const user = userEvent.setup()
  const put = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: false, message: 'failed' } })
  const client = new QueryClient()
  const channel = { id: 17, weight: 0 } as Channel
  render(
    <QueryClientProvider client={client}>
      <WeightCell channel={channel} />
    </QueryClientProvider>
  )
  expect(
    screen.getByRole('button', { name: 'Decrement Weight' })
  ).toBeDisabled()
  const increase = screen.getByRole('button', { name: 'Increment Weight' })
  increase.focus()
  await user.keyboard('{Enter}{Tab}')
  await waitFor(() => expect(put).toHaveBeenCalledTimes(1))
  expect(await screen.findByRole('button', { name: 'Weight 0' })).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Weight 0' }))
  await user.keyboard('25{Escape}')
  expect(put).toHaveBeenCalledTimes(1)
  await user.click(screen.getByRole('button', { name: 'Weight 0' }))
  await user.clear(screen.getByRole('textbox', { name: 'Weight' }))
  await user.keyboard('18{Enter}')
  await waitFor(() => expect(put).toHaveBeenCalledTimes(2))
  expect(put.mock.calls[1][1]).toEqual({ id: 17, weight: 18 })
  expect(await screen.findByRole('button', { name: 'Weight 0' })).toBeVisible()
  await act(async () => {
    useAuthStore.getState().auth.setUser({
      id: 2,
      username: 'reader',
      display_name: 'Reader',
      role: 10,
      group: 'default',
    })
  })
  expect(screen.getByText('W0')).toBeVisible()
  expect(screen.queryByRole('button', { name: 'Increment Weight' })).toBeNull()
  client.clear()
})

test.each([
  'same session',
  'new session',
  'lost permission',
  'permission restored',
  'denied write',
] as const)(
  'serializes confirmed edits across remounts and discards drafts with %s',
  async (scope) => {
    const client = new QueryClient()
    const user = userEvent.setup()
    const requests: number[] = []
    let release!: () => void
    const first = new Promise<void>((resolve) => {
      release = resolve
    })
    vi.spyOn(api, 'put').mockImplementation(async (_url, body) => {
      const weight = (body as { weight: number }).weight
      requests.push(weight)
      if (weight === 11) {
        await first
        if (scope === 'denied write') throw { response: { status: 403 } }
      }
      return { data: { success: true } }
    })
    const mount = () =>
      render(
        <QueryClientProvider client={client}>
          <WeightCell channel={makeChannel({ id: 17, weight: 10 })} />
        </QueryClientProvider>
      )
    const edit = async (value: number, next: number) => {
      await user.click(screen.getByRole('button', { name: `Weight ${value}` }))
      await user.clear(screen.getByRole('textbox', { name: 'Weight' }))
      await user.keyboard(`${next}{Enter}`)
    }
    const view = mount()
    await edit(10, 11)
    await edit(11, 12)
    await user.click(screen.getByRole('button', { name: 'Increment Weight' }))
    view.unmount()

    if (scope === 'new session') {
      useAuthStore.setState(({ auth }) => ({
        auth: {
          ...auth,
          session: {
            sid: 'new',
            current: true,
            login_method: 'test',
            ip: '',
            user_agent: '',
            created_at: 0,
            last_active_at: 0,
            expires_at: 0,
          },
        },
      }))
    } else if (scope === 'lost permission' || scope === 'permission restored') {
      useAuthStore
        .getState()
        .auth.setUser({ id: 1, username: 'reader', role: 10 })
      if (scope === 'permission restored') {
        useAuthStore
          .getState()
          .auth.setUser({ id: 1, username: 'root', role: 100 })
      }
    } else if (scope === 'same session') {
      mount()
      await edit(12, 14)
    }

    const listKey = channelsQueryKeys.list({})
    client.setQueryData(listKey, {
      success: true,
      data: { items: [makeChannel({ id: 17, weight: 30 })] },
    })
    const before = [...requests]
    await act(async () => {
      release()
      await first
    })
    expect(before).toEqual([11])
    expect(client.getQueryData(listKey)).toMatchObject({
      data: { items: [{ weight: scope === 'same session' ? 14 : 30 }] },
    })
    expect(requests).toEqual(scope === 'same session' ? [11, 12, 14] : [11])
    client.clear()
    useAuthStore.getState().auth.reset()
  }
)

test.each(['refresh', 'failed save'])(
  'unmodified weight follows %s without writing on blur',
  async (change) => {
    const user = userEvent.setup()
    const client = new QueryClient()
    let fail!: () => void
    const response = new Promise<void>((resolve) => {
      fail = resolve
    })
    const put = vi.spyOn(api, 'put').mockImplementation(async () => {
      await response
      return { data: { success: false, message: 'failed' } }
    })
    const cell = (weight: number) => (
      <QueryClientProvider client={client}>
        <WeightCell channel={makeChannel({ id: 17, weight })} />
      </QueryClientProvider>
    )
    const view = render(cell(10))
    if (change === 'failed save') {
      await user.click(screen.getByRole('button', { name: 'Increment Weight' }))
      await user.tab()
    }
    await user.click(
      screen.getByRole('button', {
        name: change === 'refresh' ? 'Weight 10' : 'Weight 11',
      })
    )
    if (change === 'refresh') view.rerender(cell(20))
    await act(async () => {
      fail()
      await response
    })
    expect(screen.getByRole('textbox', { name: 'Weight' })).toHaveValue(
      change === 'refresh' ? '20' : '10'
    )
    await user.tab()
    expect(put).toHaveBeenCalledTimes(change === 'refresh' ? 0 : 1)
    client.clear()
  }
)

test('failed channel disable does not announce success or invoke the success callback', async () => {
  vi.spyOn(api, 'post').mockRejectedValue({
    response: {
      status: 503,
      data: { success: false, message: 'Failed to update channel' },
    },
  })
  const success = vi.spyOn(toast, 'success')
  const error = vi.spyOn(toast, 'error')
  const complete = vi.fn()
  await handleDisableChannel(3, undefined, complete)
  expect(success).not.toHaveBeenCalled()
  expect(complete).not.toHaveBeenCalled()
  expect(error).toHaveBeenCalledOnce()
})

test('duplicate weight submissions across editors share one result and preserve an explicit undo', async () => {
  const client = new QueryClient()
  let release!: () => void
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  const submit = async (value: number) => {
    const write = channelFieldWriter(client, 3, 'weight')
    return write(value, async () => {
      sent.push(value)
      await gate
      return true
    })
  }
  const sent: number[] = []
  const responses = [submit(11), submit(11), submit(12), submit(11)]
  expect(sent).toEqual([11])
  release()
  expect(await Promise.all(responses)).toEqual([true, true, true, true])
  expect(sent).toEqual([11, 12, 11])
  client.clear()
})

test('tag aggregation treats minus one as a priority, including the first member', () => {
  const [row] = aggregateChannelsByTag([
    makeChannel({ id: 1, tag: 'vip', priority: -1, weight: 0 }),
    makeChannel({ id: 2, tag: 'vip', priority: 5, weight: 0 }),
  ])
  expect(row).toMatchObject({ priority: null, weight: 0 })
})

test('inline routing rejects malformed and excessive values without clamping legacy priorities', async () => {
  const user = userEvent.setup()
  const put = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true } })
  const channel = makeChannel({ id: 17, weight: 999999, priority: 1000009 })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <WeightCell channel={channel} />
      <PriorityCell channel={channel} />
    </QueryClientProvider>
  )
  expect(
    screen.getByRole('button', { name: 'Increment Weight' })
  ).toBeDisabled()
  expect(
    screen.getByRole('button', { name: 'Decrement Priority' })
  ).toBeDisabled()
  for (const value of ['2.5', '1000000', '-1', '12x']) {
    await user.click(screen.getByRole('button', { name: 'Weight 999999' }))
    const input = screen.getByRole('textbox', { name: 'Weight' })
    fireEvent.change(input, { target: { value } })
    expect(input).toHaveAttribute('aria-invalid', 'true')
    await user.keyboard('{Enter}')
    expect(put).not.toHaveBeenCalled()
  }
  await user.click(screen.getByRole('button', { name: 'Priority 1000009' }))
  const input = screen.getByRole('textbox', { name: 'Priority' })
  expect(input).toHaveValue('1000009')
  fireEvent.change(input, { target: { value: '-999' } })
  await user.keyboard('{Enter}')
  await waitFor(() => expect(put).toHaveBeenCalledOnce())
  expect(put.mock.calls[0][1]).toEqual({ id: 17, priority: -999 })
})

test('saving an explicit zero over a missing weight sends the change', async () => {
  const user = userEvent.setup()
  const put = vi
    .spyOn(api, 'put')
    .mockResolvedValue({ data: { success: true } })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <WeightCell channel={makeChannel({ id: 18, weight: null })} />
    </QueryClientProvider>
  )
  await user.click(screen.getByRole('button', { name: 'Weight –' }))
  await user.clear(screen.getByRole('textbox', { name: 'Weight' }))
  await user.keyboard('0{Enter}')
  await waitFor(() => expect(put).toHaveBeenCalledOnce())
  expect(put.mock.calls[0][1]).toEqual({ id: 18, weight: 0 })
  expect(
    await screen.findByRole('button', { name: 'Weight 0' })
  ).toHaveAccessibleDescription(/zero weight can still receive requests/)
})
