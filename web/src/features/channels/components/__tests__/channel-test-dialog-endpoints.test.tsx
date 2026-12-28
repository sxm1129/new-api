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
import { cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useEffect } from 'react'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import type { TaskPluginOption } from '../../api'
import { channelSchema, type Channel } from '../../types'
import { ChannelsProvider, useChannels } from '../channels-provider'
import { ChannelTestDialog } from '../dialogs/channel-test-dialog'

const originalAuth = useAuthStore.getState().auth
const pluginOptions: TaskPluginOption[] = [
  {
    key: 'relay-x',
    name: 'Relay X',
    models: ['model-a'],
    provider: true,
    relayPaths: ['/v1/responses', '/v1/messages'],
  },
  {
    key: 'hybrid-h100',
    name: 'Hybrid H100',
    models: ['ltx-2.3'],
    task: true,
    provider: true,
    relayPaths: ['/v1/images/generations', '/v1/messages'],
    relayRoutes: [
      {
        key: '/v1/images/generations|flux3',
        incoming_path: '/v1/images/generations',
        upstream_path: '/images',
        models: ['flux3'],
        default_enabled: true,
      },
      {
        key: '/v1/messages|claude-opt',
        incoming_path: '/v1/messages',
        upstream_path: '/messages',
        models: ['claude-opt'],
        default_enabled: false,
      },
    ],
  },
]

function OpenDialog(props: { channel: Channel }) {
  const { setCurrentRow } = useChannels()
  useEffect(() => {
    setCurrentRow(props.channel)
  }, [props.channel, setCurrentRow])
  return <ChannelTestDialog open onOpenChange={() => {}} />
}

function channel(
  type: number,
  setting = '',
  models = 'model-a',
  settings = ''
) {
  return channelSchema.parse({
    id: 9,
    name: 'Test channel',
    type,
    key: '',
    status: 1,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    models,
    setting,
    settings,
  })
}

beforeEach(() => {
  useAuthStore.setState({
    auth: {
      ...originalAuth,
      user: { id: 1, username: 'root', role: ROLE.SUPER_ADMIN },
    },
  })
  vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (url === '/api/task_plugin_options') {
      return { data: { success: true, data: pluginOptions } }
    }
    throw new Error(`Unexpected GET ${url}`)
  })
})

afterEach(() => {
  cleanup()
  useAuthStore.setState({ auth: originalAuth })
  vi.restoreAllMocks()
})

async function endpointOptions() {
  const user = userEvent.setup()
  await user.click(
    await screen.findByRole('combobox', { name: 'Endpoint Type' })
  )
  return within(await screen.findByRole('listbox'))
    .getAllByRole('option')
    .map((option) => option.textContent)
}

test('a plugin channel offers only the endpoints its plugin relays', async () => {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel(61, '{"task_plugin_key":"relay-x"}')} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await vi.waitFor(() =>
    expect(api.get).toHaveBeenCalledWith('/api/task_plugin_options')
  )
  expect(await endpointOptions()).toEqual([
    'Auto detect (default)',
    'OpenAI Responses (/v1/responses)',
    'Anthropic (/v1/messages)',
  ])
})

test('a built-in channel offers every endpoint', async () => {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel(1)} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  const options = await endpointOptions()
  expect(options).toHaveLength(9)
  expect(options).toContain('OpenAI (/v1/chat/completions)')
  expect(api.get).not.toHaveBeenCalledWith('/api/task_plugin_options')
})

test('batch failure details copy only the safe code and local request ID', async () => {
  const user = userEvent.setup()
  const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue()
  const requestId = '20260829150203123456789f35f8a90abcdefgh'
  vi.mocked(api.get).mockResolvedValueOnce({
    data: {
      success: false,
      message: 'private-marker',
      error_code: 'bad_response_body',
      request_id: requestId,
    },
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel(1)} />
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await user.click(await screen.findByRole('button', { name: /Test all/ }))
  await user.click(await screen.findByRole('button', { name: 'Details' }))
  expect(document.body).not.toHaveTextContent('private-marker')
  await user.click(await screen.findByRole('button', { name: 'Copy' }))
  expect(copy).toHaveBeenCalledWith(expect.stringContaining(requestId))
  expect(copy).toHaveBeenCalledWith(
    expect.stringContaining('bad_response_body')
  )
  expect(copy).not.toHaveBeenCalledWith(
    expect.stringContaining('private-marker')
  )
})

test('hybrid plugin channel dialog respects plugin_routes toggles and skips untestable task models', async () => {
  const user = userEvent.setup()
  vi.mocked(api.get).mockImplementation(async (url, config) => {
    if (url === '/api/task_plugin_options') {
      return { data: { success: true, data: pluginOptions } }
    }
    if (url === '/api/channel/test/9') {
      return { data: { success: true, time: 0.4, params: config?.params } }
    }
    throw new Error(`Unexpected GET ${url}`)
  })

  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog
          channel={channel(
            61,
            '{"task_plugin_key":"hybrid-h100"}',
            'ltx-2.3,flux3'
          )}
        />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await vi.waitFor(() =>
    expect(api.get).toHaveBeenCalledWith('/api/task_plugin_options')
  )

  // Disabled-by-default /v1/messages route is excluded from endpoint dropdown.
  expect(await endpointOptions()).toEqual([
    'Auto detect (default)',
    'Image Generation (/v1/images/generations)',
  ])
  await user.keyboard('{Escape}')

  // Untestable task model ltx-2.3 renders Not supported badge; Test all targets only flux3 (1 model).
  expect(await screen.findByText('Not supported')).toBeVisible()
  const testAllButton = await screen.findByRole('button', {
    name: 'Test all 1 models',
  })
  await user.click(testAllButton)

  await vi.waitFor(() =>
    expect(api.get).toHaveBeenCalledWith(
      '/api/channel/test/9',
      expect.objectContaining({ params: { model: 'flux3' } })
    )
  )
  expect(api.get).not.toHaveBeenCalledWith(
    '/api/channel/test/9',
    expect.objectContaining({ params: { model: 'ltx-2.3' } })
  )
  expect(
    screen.queryByRole('button', { name: /Delete failed models/ })
  ).not.toBeInTheDocument()
})

test('batch test marks server channel_test_not_supported responses as Not supported without showing Delete failed models', async () => {
  const user = userEvent.setup()
  vi.mocked(api.get).mockResolvedValueOnce({
    data: {
      success: false,
      message: 'Channel test is not supported',
      error_code: 'channel_test_not_supported',
      time: 0,
    },
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel(1, '', 'sora-2')} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await user.click(await screen.findByRole('button', { name: /Test all/ }))
  expect(await screen.findByText('Not supported')).toBeVisible()
  expect(
    screen.queryByRole('button', { name: /Delete failed models/ })
  ).not.toBeInTheDocument()
})

test('blocks deleting failed models when all models failed instead of sending empty models', async () => {
  const user = userEvent.setup()
  const putSpy = vi.spyOn(api, 'put')
  vi.mocked(api.get).mockResolvedValueOnce({
    data: {
      success: false,
      message: 'upstream timeout',
      error_code: 'timeout',
      time: 0,
    },
  })

  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel(1, '', 'gpt-4o')} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await user.click(await screen.findByRole('button', { name: /Test all/ }))

  const deleteButton = await screen.findByRole('button', {
    name: /Delete failed models \(1\)/,
  })
  expect(deleteButton).toBeDisabled()
  expect(
    screen.getByText(
      'A channel must keep at least one model. Disable the channel instead.'
    )
  ).toBeVisible()
  expect(putSpy).not.toHaveBeenCalled()
})

test('disables Delete failed models without channel:write permission and allows partial deletion with write permission', async () => {
  const user = userEvent.setup()
  const putSpy = vi.spyOn(api, 'put').mockResolvedValue({
    data: { success: true, data: { id: 9, models: 'gpt-4o' } },
  })
  vi.mocked(api.get).mockImplementation(async (url, config) => {
    if (url === '/api/channel/test/9') {
      const model = (config?.params as { model?: string } | undefined)?.model
      if (model === 'bad-model') {
        return {
          data: {
            success: false,
            message: 'model failed',
            error_code: 'upstream_error',
            time: 0,
          },
        }
      }
      return { data: { success: true, time: 0.2 } }
    }
    throw new Error(`Unexpected GET ${url}`)
  })

  // Admin with operate only (no write permission) cannot delete failed models.
  useAuthStore.setState({
    auth: {
      ...originalAuth,
      user: {
        id: 2,
        username: 'operator',
        role: ROLE.ADMIN,
        permissions: {
          admin_permissions: {
            channel: { read: true, operate: true, write: false },
          },
        },
      },
    },
  })

  const view = render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel(1, '', 'gpt-4o,bad-model')} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await user.click(await screen.findByRole('button', { name: /Test all/ }))
  const disabledDeleteBtn = await screen.findByRole('button', {
    name: /Delete failed models \(1\)/,
  })
  expect(disabledDeleteBtn).toBeDisabled()
  expect(putSpy).not.toHaveBeenCalled()
  view.unmount()

  // Super admin (has write permission) can delete the failed model while keeping gpt-4o.
  useAuthStore.setState({
    auth: {
      ...originalAuth,
      user: { id: 1, username: 'root', role: ROLE.SUPER_ADMIN },
    },
  })

  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel(1, '', 'gpt-4o,bad-model')} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await user.click(await screen.findByRole('button', { name: /Test all/ }))
  const enabledDeleteBtn = await screen.findByRole('button', {
    name: /Delete failed models \(1\)/,
  })
  expect(enabledDeleteBtn).toBeEnabled()
  await user.click(enabledDeleteBtn)
  await user.click(await screen.findByRole('button', { name: 'Delete' }))

  await vi.waitFor(() =>
    expect(putSpy).toHaveBeenCalledWith(
      '/api/channel/',
      expect.objectContaining({ id: 9, models: 'gpt-4o' }),
      expect.anything()
    )
  )
})

test('opens model pricing settings with noopener,noreferrer when model price is missing', async () => {
  const user = userEvent.setup()
  const openSpy = vi.spyOn(window, 'open').mockImplementation(() => null)
  vi.mocked(api.get).mockResolvedValueOnce({
    data: {
      success: false,
      message: 'model price not configured',
      error_code: 'model_price_error',
      time: 0,
    },
  })

  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <OpenDialog channel={channel(1, '', 'gpt-4o')} />
      </ChannelsProvider>
    </QueryClientProvider>
  )

  await user.click(await screen.findByRole('button', { name: /Test all/ }))
  await user.click(
    await screen.findByRole('button', { name: 'Go to Settings' })
  )

  expect(openSpy).toHaveBeenCalledWith(
    '/system-settings/billing/model-pricing',
    '_blank',
    'noopener,noreferrer'
  )
})
