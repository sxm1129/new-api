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
  redirect,
  RouterProvider,
} from '@tanstack/react-router'
import {
  act,
  cleanup,
  render,
  renderHook,
  screen,
  waitFor,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { createInstance } from 'i18next'
import { I18nextProvider } from 'react-i18next'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { TooltipProvider } from '@/components/ui/tooltip'
import { api } from '@/lib/api'
import { resolveLegacyRoute } from '@/lib/legacy-route'
import { createAppQueryClient } from '@/lib/query-client'
import { Route as ChannelsRoute } from '@/routes/_authenticated/channels'
import { useAuthStore } from '@/stores/auth-store'

import { Channels } from '../..'
import { channelGroupOptions, channelsQueryKeys } from '../../lib'
import type {
  Channel,
  GetChannelsParams,
  GetModelRoutingParams,
} from '../../types'
import { ChannelsPrimaryButtons } from '../channels-primary-buttons'
import { ChannelsProvider, useChannels } from '../channels-provider'
import { ChannelsTable } from '../channels-table'
import { ModelRoutingView } from '../model-routing-view'

const originalAdapter = api.defaults.adapter
const i18n = createInstance()
await i18n.init({
  lng: 'en',
  resources: { en: { translation: {} } },
  initAsync: false,
})
const clients: QueryClient[] = []

function channel(name: string): Channel {
  return {
    id: 3,
    type: 1,
    key: '',
    status: 1,
    name,
    weight: 10,
    priority: 1,
    created_time: 0,
    test_time: 0,
    response_time: 0,
    other: '',
    balance: 0,
    balance_updated_time: 0,
    models: 'gpt-4o',
    group: 'vip',
    used_quota: 0,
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
  }
}

beforeEach(() => {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'root', role: 100 })
  vi.spyOn(window, 'scrollTo').mockImplementation(() => {})
  localStorage.clear()
})

afterEach(() => {
  cleanup()
  useAuthStore.getState().auth.reset()
  api.defaults.adapter = originalAdapter
  localStorage.clear()
  clients.splice(0).forEach((client) => client.clear())
  vi.restoreAllMocks()
})

async function renderChannelsPage(
  searchGate: () => Promise<void>,
  expectData = true
) {
  const post = vi.spyOn(api, 'post').mockResolvedValue({
    data: { success: true, data: { items: [channel('prod')], total: 1 } },
  })
  const get = vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (url === '/api/channel/search') {
      await searchGate()
      return {
        data: {
          success: true,
          data: { items: [channel('prod')], total: 1, type_counts: {} },
        },
      }
    }
    return { data: { success: true, data: ['vip'] } }
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const initialEntry =
    '/channels/?filter=legacy-marker&group=%5B%22vip%22%5D&status=%5B%22enabled%22%5D&model=gpt-4o'
  const router = await mountPage(client, initialEntry)
  if (expectData) {
    expect((await screen.findAllByText('prod')).length).toBeGreaterThan(0)
  }
  return { get, post, router, client }
}

function DialogTarget() {
  const { open, currentRow } = useChannels()
  return open && currentRow ? (
    <output>
      {open}/{currentRow.name}
    </output>
  ) : null
}

async function mountPage(
  client: QueryClient,
  initialEntry: string,
  mode: 'table' | 'dual' | 'full' = 'table'
) {
  clients.push(client)
  const route = getRouteApi('/_authenticated/channels/')
  const root = createRootRoute({
    beforeLoad: ({ location }) => {
      const href = resolveLegacyRoute(location.href)
      if (href) throw redirect({ href, replace: true })
    },
  })
  const auth = createRoute({ getParentRoute: () => root, id: '_authenticated' })
  const channelsRoute = createRoute({
    getParentRoute: () => auth,
    path: 'channels/',
    validateSearch: ChannelsRoute.options.validateSearch,
    component: function ChannelsPage() {
      const search = route.useSearch()
      if (mode === 'full') {
        return (
          <TooltipProvider>
            <Channels />
          </TooltipProvider>
        )
      }
      return (
        <TooltipProvider>
          <ChannelsProvider>
            {mode === 'dual' && <ChannelsPrimaryButtons />}
            {search.view === 'model-routing' ? (
              <ModelRoutingView />
            ) : (
              <ChannelsTable />
            )}
            <DialogTarget />
          </ChannelsProvider>
        </TooltipProvider>
      )
    },
  })
  const other = createRoute({
    getParentRoute: () => auth,
    path: '403',
    component: () => null,
  })
  const router = createRouter({
    routeTree: root.addChildren([auth.addChildren([channelsRoute, other])]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
  })
  await router.load()
  render(
    <I18nextProvider i18n={i18n}>
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    </I18nextProvider>
  )
  return router
}

it('strips legacy search text before fetching and isolates each private search from URLs and cache keys', async () => {
  const { get, post, router, client } = await renderChannelsPage(async () => {})
  expect(router.state.location.href).not.toContain('legacy-marker')
  expect(JSON.stringify(get.mock.calls)).not.toContain('legacy-marker')
  expect(post).not.toHaveBeenCalled()
  const user = userEvent.setup()
  const input = screen.getByPlaceholderText('Filter by name or ID...')
  for (const keyword of ['private-marker', 'another-marker']) {
    await user.clear(input)
    await user.type(input, keyword)
    await waitFor(() =>
      expect(post).toHaveBeenLastCalledWith(
        '/api/channel/search',
        { keyword },
        expect.objectContaining({
          params: expect.objectContaining({
            group: 'vip',
            status: 'enabled',
            model: 'gpt-4o',
          }),
        })
      )
    )
    expect(router.state.location.href).not.toContain(keyword)
    expect(JSON.stringify(get.mock.calls)).not.toContain(keyword)
    expect(JSON.stringify(post.mock.calls.at(-1)?.[2]?.params)).not.toContain(
      keyword
    )
    expect(
      JSON.stringify(
        client
          .getQueryCache()
          .getAll()
          .map((q) => q.queryKey)
      )
    ).not.toContain(keyword)
  }
})

it('refetches the channel list with the current filters and marks Refresh busy while it runs', async () => {
  let gate = Promise.resolve()
  const { get } = await renderChannelsPage(() => gate)
  const searchCalls = () =>
    get.mock.calls.filter(([url]) => url === '/api/channel/search')
  const refresh = screen.getByRole('button', { name: 'Refresh' })
  expect(searchCalls()).toHaveLength(1)
  expect(refresh).toHaveAttribute('aria-busy', 'false')

  let release!: () => void
  gate = new Promise((resolve) => {
    release = resolve
  })
  refresh.focus()
  await userEvent.setup().keyboard('{Enter}')

  await waitFor(() => expect(searchCalls()).toHaveLength(2))
  expect(searchCalls()[1][1]?.params).toEqual(searchCalls()[0][1]?.params)
  expect(refresh).toHaveAttribute('aria-busy', 'true')
  release()
  await waitFor(() => expect(refresh).toHaveAttribute('aria-busy', 'false'))
})

it.each(['tree', 'table', 'card'])(
  'distinguishes load errors, stale snapshots and revoked access in %s',
  async (layout) => {
    localStorage.setItem('channels:provider-layout:v2', layout)
    let status = 503
    const { client } = await renderChannelsPage(async () => {
      if (status) {
        throw Object.assign(new Error('upstream marker'), {
          response: { status },
        })
      }
    }, false)
    expect(
      await screen.findByText(
        'Failed to fetch channels. Please try again later'
      )
    ).toBeVisible()
    expect(screen.queryByText('No Channels Found')).toBeNull()
    const user = userEvent.setup()
    status = 0
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect((await screen.findAllByText('prod')).length).toBeGreaterThan(0)
    status = 503
    await act(async () => {
      await client.invalidateQueries({ queryKey: ['channels'] })
    })
    expect(
      await screen.findByText(
        'Refresh failed. Showing the last successful snapshot.'
      )
    ).toBeVisible()
    expect(screen.getAllByText('prod')[0].closest('[inert]')).toBeNull()
    expect(screen.getByText('W10')).toBeVisible()
    expect(
      screen.queryByRole('button', {
        name: /Increment Weight|Disable|Open menu|Test Connection/,
      })
    ).toBeNull()
    status = 403
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(screen.queryByText('prod')).toBeNull())
    expect(screen.queryByText('upstream marker')).toBeNull()
  }
)

function pendingRead() {
  let release!: () => void
  const promise = new Promise<void>((resolve) => {
    release = resolve
  })
  return { promise, release }
}

it.each(['/channels/', '/channels/?model=gpt-4o'])(
  'ignores an older GET that completes after consecutive successful saves at %s',
  async (entry) => {
    localStorage.setItem('channels:provider-layout:v2', 'table')
    const previous = pendingRead()
    let weight = 10
    const reads: number[] = []
    api.defaults.adapter = async (config) => {
      let data: unknown = []
      if (config.method === 'put') {
        weight = JSON.parse(config.data).weight
      } else if (
        config.url === '/api/channel' ||
        config.url === '/api/channel/search'
      ) {
        data = { items: [{ ...channel('prod'), weight }], total: 1 }
        reads.push(weight)
        if (weight === 11) await previous.promise
      }
      return {
        data: { success: true, data },
        config,
        headers: {},
        status: 200,
        statusText: 'OK',
      }
    }
    const client = createAppQueryClient()
    const user = userEvent.setup()
    await mountPage(client, entry)
    try {
      for (const next of [11, 12]) {
        await user.click(
          await screen.findByRole('button', { name: 'Increment Weight' })
        )
        await user.tab()
        await waitFor(() => expect(weight).toBe(next))
        if (next === 11) await waitFor(() => expect(reads).toEqual([10, 11]))
      }
    } finally {
      previous.release()
    }
    await waitFor(() => expect(client.isFetching()).toBe(0))
    expect(reads).toEqual([10, 11, 12])
    expect(screen.getByRole('button', { name: 'Weight 12' })).toBeVisible()
  }
)

it('keeps a failed private search editable and clears it without exposing it in history', async () => {
  const { post, router } = await renderChannelsPage(async () => {})
  post.mockRejectedValueOnce({ response: { status: 503 } })
  const user = userEvent.setup()
  const input = () => screen.getByPlaceholderText('Filter by name or ID...')
  await user.type(input(), 'private-marker')
  expect(
    await screen.findByText('Failed to fetch channels. Please try again later')
  ).toBeVisible()
  expect(input()).toHaveValue('private-marker')
  expect(input()).toHaveFocus()
  expect(router.state.location.href).not.toContain('private-marker')
  await user.clear(input())
  expect(await screen.findByText('prod')).toBeVisible()
  expect(input()).toHaveValue('')
})

it('keeps manually expanded suppliers browsable when an unfiltered refresh fails', async () => {
  let failed = false
  vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (url !== '/api/channel') return { data: { success: true, data: [] } }
    if (failed) throw { response: { status: 503 } }
    return {
      data: {
        success: true,
        data: { items: [{ ...channel('prod'), tag: 'SupplierXYZ' }], total: 1 },
      },
    }
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  await mountPage(client, '/channels/')
  const user = userEvent.setup()
  const supplier = await screen.findByRole('button', { name: /SupplierXYZ/ })
  await user.click(supplier)
  expect(await screen.findByText('prod')).toBeVisible()
  failed = true
  await user.click(screen.getByRole('button', { name: 'Refresh' }))
  expect(await screen.findByRole('alert')).toBeVisible()
  expect(screen.getByText('prod')).toBeVisible()
  expect(supplier).toHaveAttribute('aria-expanded', 'true')
  await user.click(supplier)
  expect(screen.queryByText('prod')).toBeNull()
  supplier.focus()
  await user.keyboard('{Enter}')
  expect(await screen.findByText('prod')).toBeVisible()
  expect(screen.queryByRole('button', { name: 'Open menu' })).toBeNull()
})

const routing = {
  summary: {
    total_models: 1,
    active_models: 1,
    single_point_models: 1,
    disabled_only_models: 1,
  },
  items: [
    {
      model: 'gpt-4o',
      enabled_count: 1,
      total_count: 1,
      groups: ['vip'],
      min_cost_multiplier: 1,
      channels: [
        {
          ...channel('route A'),
          tag: 'Supplier',
          tier_rank: 1,
          tier_role: 'primary',
          estimated_share: 1,
          cost_multiplier: 1,
        },
      ],
    },
  ],
}

it.each(['provider', 'model-routing'] as const)(
  'prevents stale %s actions during a filter change after a failed refresh',
  async (view) => {
    localStorage.setItem('channels:provider-layout:v2', 'table')
    let failed = false
    const pending = pendingRead()
    const get = vi.spyOn(api, 'get').mockImplementation(async (url, config) => {
      if (!url.startsWith('/api/channel')) {
        return { data: { success: true, data: [] } }
      }
      const params = config?.params as GetChannelsParams | undefined
      if (params?.group) await pending.promise
      if (failed) throw { response: { status: 503 } }
      return {
        data: {
          success: true,
          data:
            view === 'provider'
              ? { items: [channel('prod')], total: 1 }
              : routing,
        },
      }
    })
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    const router = await mountPage(client, `/channels/?view=${view}`)
    const test = view === 'provider' ? 'Test Connection' : 'Test Model'
    expect(await screen.findByRole('button', { name: test })).toBeVisible()
    failed = true
    await act(async () => {
      await client.invalidateQueries({ queryKey: ['channels'] })
    })
    await screen.findByRole('alert')
    failed = false
    try {
      await act(async () => {
        await router.navigate({
          to: '/channels',
          search: { view, group: ['vip'] },
        })
      })
      await waitFor(() =>
        expect(
          get.mock.calls.some(([, config]) => {
            const params = config?.params as GetChannelsParams | undefined
            return params?.group === 'vip'
          })
        ).toBe(true)
      )
      expect(screen.queryByRole('button', { name: test })).toBeNull()
      expect(
        screen.queryByRole('button', {
          name: /Disable|Increment Weight|Edit weight|Edit priority|Open menu/,
        })
      ).toBeNull()
    } finally {
      pending.release()
    }
    expect(await screen.findByRole('button', { name: test })).toBeVisible()
  }
)

it.each(['provider', 'model-routing'] as const)(
  'retains the %s inline retry on HTTP 500 without changing other pages',
  async (view) => {
    const navigate = vi.fn()
    const client = createAppQueryClient(navigate)
    client.setDefaultOptions({ queries: { retry: false } })
    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url.startsWith('/api/channel')) throw { response: { status: 500 } }
      return { data: { success: true, data: [] } }
    })
    await mountPage(client, `/channels/?view=${view}`)
    expect(await screen.findByRole('button', { name: 'Retry' })).toBeVisible()
    expect(navigate).not.toHaveBeenCalled()
    await expect(
      client.fetchQuery({
        queryKey: ['unrelated'],
        queryFn: async () => {
          throw { response: { status: 500 } }
        },
      })
    ).rejects.toBeDefined()
    expect(navigate).toHaveBeenCalledOnce()
  }
)

it('removes all channel snapshots and the current dialog on 403, including late reads', async () => {
  localStorage.setItem('channels:provider-layout:v2', 'table')
  let forbidden = false
  vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (!url.startsWith('/api/channel')) {
      return { data: { success: true, data: [] } }
    }
    if (forbidden) throw { response: { status: 403 } }
    return {
      data: {
        success: true,
        data: url.endsWith('model-routing')
          ? routing
          : { items: [channel('prod')], total: 1 },
      },
    }
  })
  const client = createAppQueryClient()
  const router = await mountPage(client, '/channels/?view=model-routing')
  await screen.findByText('route A')
  await act(async () => {
    await router.navigate({ to: '/channels', search: { view: 'provider' } })
  })
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', { name: 'Edit' }))
  expect(screen.getByText('update-channel/prod')).toBeVisible()
  const oldPage = channelsQueryKeys.list({ p: 2 })
  const details = channelsQueryKeys.detail(3)
  client.setQueryData(oldPage, channel('old page'))
  client.setQueryData(details, channel('old detail'))
  const late = pendingRead()
  const inFlight = client
    .fetchQuery({
      queryKey: oldPage,
      staleTime: 0,
      queryFn: async () => {
        await late.promise
        return channel('late response')
      },
    })
    .catch(() => undefined)
  forbidden = true
  await user.click(screen.getByRole('button', { name: 'Refresh' }))
  await screen.findByText('You do not have permission to perform this action.')
  late.release()
  await inFlight
  expect(screen.queryByText('update-channel/prod')).toBeNull()
  expect(client.getQueryData(oldPage)).toBeFalsy()
  expect(client.getQueryData(details)).toBeFalsy()
  await act(async () => {
    await router.navigate({
      to: '/channels',
      search: { view: 'model-routing' },
    })
  })
  expect(screen.queryByText('route A')).toBeNull()
  expect(
    await screen.findByText(
      'You do not have permission to perform this action.'
    )
  ).toBeVisible()
  forbidden = false
  await user.click(screen.getByRole('button', { name: 'Retry' }))
  expect(await screen.findByText('route A')).toBeVisible()
})

it('keeps unavailable and enabled filters exclusive across view changes, history and storage', async () => {
  const requests: GetModelRoutingParams[] = []
  localStorage.setItem('channel-status-filter', 'enabled')
  vi.spyOn(api, 'get').mockImplementation(async (url, config) => {
    if (url.endsWith('model-routing')) {
      expect(config?.params).toBeDefined()
      requests.push(config?.params as GetModelRoutingParams)
      return { data: { success: true, data: routing } }
    }
    return { data: { success: true, data: [] } }
  })
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const router = await mountPage(client, '/channels/?view=provider', 'dual')
  const user = userEvent.setup()
  await user.click(await screen.findByText('By Model Routing'))
  await user.click(await screen.findByRole('button', { name: /Unavailable/ }))
  await waitFor(() => expect(requests.at(-1)?.disabled_only).toBe(true))
  await user.click(screen.getByText('By Supplier'))
  await user.click(screen.getByText('By Model Routing'))
  await waitFor(() => expect(requests.length).toBeGreaterThanOrEqual(3))
  expect(requests.at(-1)?.status).toBe('enabled')
  expect(requests.at(-1)?.disabled_only).toBeUndefined()
  for (const path of [
    '/channels/?view=model-routing&disabledOnly=true',
    '/channels/?view=model-routing&disabledOnly=true&status=%5B%22enabled%22%5D',
  ]) {
    await act(async () => {
      router.history.push(path)
      await router.load()
    })
    expect(requests.at(-1)?.disabled_only).toBe(true)
    expect(requests.at(-1)?.status).toBeUndefined()
  }
})

it('opens unchanged channel details after revalidation and closes the editor when a detail read is denied', async () => {
  const client = createAppQueryClient()
  const key = channelsQueryKeys.detail(3)
  client.setQueryData(key, { success: true, data: channel('route A') })
  let denied = false
  vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (url.endsWith('model-routing')) {
      return { data: { success: true, data: routing } }
    }
    if (url === '/api/channel/3') {
      if (denied) throw { response: { status: 403 } }
      return { data: { success: true, data: channel('route A') } }
    }
    return { data: { success: true, data: [] } }
  })
  await mountPage(client, '/channels/?view=model-routing')
  const user = userEvent.setup()
  await user.click(await screen.findByRole('button', { name: 'Edit' }))
  await waitFor(() => expect(client.isFetching()).toBe(0))
  expect(screen.getByText('update-channel/route A')).toBeVisible()
  denied = true
  await user.click(screen.getByRole('button', { name: 'Edit' }))
  await screen.findByText('You do not have permission to perform this action.')
  expect(screen.queryByText('update-channel/route A')).toBeNull()
  expect(client.getQueryData(key)).toBeUndefined()
})

function pageData(url: string) {
  if (url === '/api/channel') return { items: [channel('prod')], total: 1 }
  if (url === '/api/channel/model-routing') return routing
  if (url === '/api/channel/ops') return { retry_times: 6 }
  if (url === '/api/channel/3') return channel('prod')
  if (url === '/api/channel/models') return [{ id: 'gpt-4o' }]
  return []
}

it('removes rendered channel data and active dialogs on same-session read revocation', async () => {
  localStorage.setItem('channels:provider-layout:v2', 'table')
  const client = createAppQueryClient()
  const setAccess = (read: boolean) =>
    useAuthStore.getState().auth.setUser({
      id: 1,
      username: 'admin',
      role: 10,
      permissions: { admin_permissions: { channel: { read, write: true } } },
    })
  setAccess(true)
  vi.spyOn(api, 'get').mockImplementation(async (url) => ({
    data: { success: true, data: pageData(url) },
  }))
  await mountPage(client, '/channels/', 'full')
  await userEvent.click(await screen.findByRole('button', { name: 'Edit' }))
  await screen.findByDisplayValue('prod')
  await act(async () => setAccess(false))
  expect(screen.queryByText('prod')).toBeNull()
  expect(screen.queryByDisplayValue('prod')).toBeNull()
  expect(screen.queryByText(/Max Retries/)).toBeNull()
  expect(client.getQueryData(channelsQueryKeys.detail(3))).toBeFalsy()
  expect(client.getQueryData(['channel-ops'])).toBeFalsy()
})

it('clears a pending upstream preview on denial and ignores the late apply result', async () => {
  const client = createAppQueryClient()
  clients.push(client)
  const gate = pendingRead()
  vi.spyOn(api, 'post').mockImplementation(async () => {
    await gate.promise
    return { data: { success: true, data: { added_models: ['gpt-new'] } } }
  })
  const { result } = renderHook(useChannels, {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>
        <ChannelsProvider>{children}</ChannelsProvider>
      </QueryClientProvider>
    ),
  })
  act(() => result.current.upstream.openModal(channel('prod'), ['gpt-new']))
  let apply!: Promise<void>
  act(() => {
    apply = result.current.upstream.applyUpdates({ addModels: ['gpt-new'] })
  })
  expect(result.current.upstream.applyLoading).toBe(true)
  await act(async () => {
    await expect(
      client.fetchQuery({
        queryKey: channelsQueryKeys.detail(3),
        meta: { channelRead: true },
        queryFn: async () => {
          throw { response: { status: 403 } }
        },
      })
    ).rejects.toBeDefined()
  })
  try {
    expect(result.current.upstream.channel).toBeNull()
    expect(result.current.upstream.showModal).toBe(false)
  } finally {
    gate.release()
    await act(async () => {
      await apply
    })
  }
  expect(result.current.upstream.result).toBeNull()
})

it('evicts hidden model and retry data when a provider refresh is denied after navigation', async () => {
  localStorage.setItem('channels:provider-layout:v2', 'table')
  const client = createAppQueryClient()
  const gate = pendingRead()
  let forbidden = false
  vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (forbidden && url.startsWith('/api/channel')) {
      await gate.promise
      throw { response: { status: 403 } }
    }
    return { data: { success: true, data: pageData(url) } }
  })
  const router = await mountPage(
    client,
    '/channels/?view=model-routing',
    'full'
  )
  await screen.findByText('route A')
  await act(async () => {
    await router.navigate({ to: '/channels', search: { view: 'provider' } })
  })
  await screen.findByText('prod')
  forbidden = true
  await userEvent.click(screen.getByRole('button', { name: 'Refresh' }))
  expect(client.isFetching()).toBeGreaterThan(0)
  await act(async () => {
    await router.navigate({ to: '/403' })
  })
  gate.release()
  await waitFor(() => expect(client.isFetching()).toBe(0))
  await act(async () => {
    await router.navigate({
      to: '/channels',
      search: { view: 'model-routing' },
    })
  })
  expect(screen.queryByText('route A')).toBeNull()
  expect(screen.queryByText(/Max Retries/)).toBeNull()
})

it.each(['/api/channel/models', '/api/channel/default_base_urls'])(
  'closes the drawer and evicts snapshots on denied %s',
  async (endpoint) => {
    localStorage.setItem('channels:provider-layout:v2', 'table')
    const client = createAppQueryClient()
    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === endpoint) throw { response: { status: 403 } }
      return { data: { success: true, data: pageData(url) } }
    })
    await mountPage(client, '/channels/', 'full')
    await userEvent.click(await screen.findByRole('button', { name: 'Edit' }))
    await screen.findByText(
      'You do not have permission to perform this action.'
    )
    expect(screen.queryByText('prod')).toBeNull()
    expect(screen.queryByDisplayValue('prod')).toBeNull()
    expect(screen.queryByText(/Max Retries/)).toBeNull()
  }
)

it.each(['provider', 'model-routing'])(
  'keeps the full %s page available after a group query returns 500',
  async (view) => {
    localStorage.setItem('channels:provider-layout:v2', 'table')
    const navigate = vi.fn()
    const client = createAppQueryClient(navigate)
    client.setDefaultOptions({ queries: { retry: false } })
    let groups = 0
    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/group/' && ++groups === 1) {
        throw { response: { status: 500 } }
      }
      return { data: { success: true, data: pageData(url) } }
    })
    await mountPage(client, `/channels/?view=${view}`, 'full')
    await screen.findByText(view === 'provider' ? 'prod' : 'route A')
    await waitFor(() =>
      expect(client.getQueryState(channelGroupOptions.queryKey)?.status).toBe(
        'error'
      )
    )
    expect(navigate).not.toHaveBeenCalled()
    expect(groups).toBe(1)
    await userEvent.click(screen.getByRole('button', { name: 'Refresh' }))
    await waitFor(() => expect(groups).toBe(2))
  }
)

it('keeps the last list read-only after a connection test triggers a failed refresh', async () => {
  localStorage.setItem('channels:provider-layout:v2', 'card')
  const client = createAppQueryClient()
  const user = userEvent.setup()
  let tested = false
  vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (url.startsWith('/api/channel/test/')) {
      tested = true
      return { data: { success: true, time: 0.12 } }
    }
    if (tested && url === '/api/channel') throw { response: { status: 503 } }
    return { data: { success: true, data: pageData(url) } }
  })
  await mountPage(client, '/channels/', 'full')
  await user.click(
    await screen.findByRole('button', { name: 'Test Channel Connection' })
  )
  await user.click(await screen.findByRole('button', { name: /Test all/ }))
  await waitFor(() => expect(tested).toBe(true))
  await waitFor(() => expect(client.isFetching()).toBe(0))
  await user.keyboard('{Escape}')
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
  expect(
    await screen.findByText(
      'Refresh failed. Showing the last successful snapshot.'
    )
  ).toBeVisible()
  expect(screen.queryByRole('button', { name: 'Increment Weight' })).toBeNull()
})

it.each(['save', 'refresh'])(
  'increments from the committed weight after switching to card view during %s',
  async (phase) => {
    localStorage.setItem('channels:provider-layout:v2', 'table')
    const client = createAppQueryClient()
    const user = userEvent.setup()
    const gate = pendingRead()
    let weight = 10
    const sent: number[] = []
    let refreshing = false
    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      const data =
        url === '/api/channel'
          ? { items: [{ ...channel('prod'), weight }], total: 1 }
          : pageData(url)
      if (phase === 'refresh' && url === '/api/channel' && weight === 11) {
        refreshing = true
        await gate.promise
      }
      return { data: { success: true, data } }
    })
    vi.spyOn(api, 'put').mockImplementation(async (_url, data) => {
      const next = (data as { weight: number }).weight
      sent.push(next)
      if (phase === 'save') await gate.promise
      weight = next
      return { data: { success: true } }
    })
    await mountPage(client, '/channels/', 'full')
    await user.click(
      await screen.findByRole('button', { name: 'Increment Weight' })
    )
    await user.tab()
    try {
      await waitFor(() => expect(sent).toEqual([11]))
      if (phase === 'refresh') {
        await waitFor(() => expect(refreshing).toBe(true))
      }
      await user.click(screen.getByRole('button', { name: 'Card view' }))
      await screen.findByRole('button', { name: 'Weight 11' })
      await user.click(screen.getByRole('button', { name: 'Increment Weight' }))
      await user.tab()
      if (phase === 'save') expect(sent).toEqual([11])
    } finally {
      gate.release()
    }
    await waitFor(() => expect(sent).toEqual([11, 12]))
    await waitFor(() => expect(client.isFetching()).toBe(0))
    expect(screen.getByRole('button', { name: 'Weight 12' })).toBeVisible()
  }
)
