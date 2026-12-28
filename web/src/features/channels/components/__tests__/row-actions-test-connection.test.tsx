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
import type { Row } from '@tanstack/react-table'
import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, expect, test, vi } from 'vitest'

import { TooltipProvider } from '@/components/ui/tooltip'
import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import type { TaskPluginOption } from '../../api'
import { handleTestChannel } from '../../lib/channel-actions'
import { channelSchema, type Channel } from '../../types'
import { ChannelsProvider } from '../channels-provider'
import { DataTableRowActions } from '../data-table-row-actions'

const originalAuth = useAuthStore.getState().auth
const pluginOptions: TaskPluginOption[] = [
  {
    key: 'qihu360-media',
    name: 'Qihoo 360 Media',
    models: ['wan3.0-video', 'doubao-seedream-5.5'],
    task: true,
    provider: false,
    relayPaths: [],
    relayRoutes: [],
  },
  {
    key: 'dashscope-extra',
    name: 'DashScope Extra',
    models: ['tripo-h3.1'],
    task: true,
    provider: true,
    relayPaths: ['/v1/audio/speech', '/v1/audio/transcriptions'],
    relayRoutes: [
      {
        key: '/v1/audio/speech|qwen3-tts-flash',
        incoming_path: '/v1/audio/speech',
        upstream_path: '/speech',
        models: ['qwen3-tts-flash'],
        default_enabled: true,
      },
    ],
  },
  {
    key: 'h100-cluster',
    name: 'H100 Media Cluster',
    models: ['ltx-2.3'],
    task: true,
    provider: true,
    relayPaths: ['/v1/images/generations', '/v1/audio/speech'],
    relayRoutes: [
      {
        key: '/v1/images/generations|flux3',
        incoming_path: '/v1/images/generations',
        upstream_path: '/images',
        models: ['flux3'],
        default_enabled: true,
      },
      {
        key: '/v1/audio/speech|indextts',
        incoming_path: '/v1/audio/speech',
        upstream_path: '/speech',
        models: ['indextts'],
        default_enabled: true,
      },
    ],
  },
  {
    key: 'alibaba',
    name: 'Alibaba',
    models: ['wan3.0-video', 'wan2.7-videoedit'],
    channelTypes: [17],
    task: true,
    provider: false,
  },
  {
    key: 'hailuo',
    name: 'Hailuo',
    models: ['MiniMax-H3', 'MiniMax-H3-Max'],
    channelTypes: [35],
    task: true,
    provider: false,
  },
  {
    key: 'doubao',
    name: 'Doubao',
    models: ['doubao-seedance-2.0-mini', 'doubao-seedream-4.0'],
    channelTypes: [54, 45],
    task: true,
    provider: false,
  },
  {
    key: 'regex-optin-provider',
    name: 'Regex Opt-in Provider',
    models: ['gemini-2.5-pro'],
    task: false,
    provider: true,
    relayPaths: ['/v1/chat/completions'],
    relayRoutes: [
      {
        key: '/v1/chat/completions|re:^gemini-,deepseek-r1(preview)',
        incoming_path: '/v1/chat/completions',
        upstream_path: '/chat/completions',
        models: ['re:^gemini-', 'deepseek-r1(preview)'],
        default_enabled: false,
      },
    ],
  },
]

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
    if (url === '/api/channel/test/3') {
      return {
        data: {
          success: false,
          message: 'Channel test is not supported',
          error_code: 'channel_test_not_supported',
          time: 0,
        },
      }
    }
    throw new Error(`Unexpected GET ${url}`)
  })
})

afterEach(() => {
  cleanup()
  useAuthStore.setState({ auth: originalAuth })
  vi.restoreAllMocks()
})

test.each([
  { name: 'an OpenAI channel', type: 1, models: 'gpt-4o', enabled: true },
  {
    name: 'a DoubaoVideo channel',
    type: 54,
    models: 'doubao-seedance-2.0',
    enabled: false,
  },
  {
    name: 'a Sora channel',
    type: 55,
    models: 'sora-2',
    enabled: false,
  },
  {
    name: 'a built-in Ali channel with only Wan video task models',
    type: 17,
    models: 'wan3.0-video,wan2.7-videoedit',
    enabled: false,
  },
  {
    name: 'a built-in Ali hybrid channel with chat and video models',
    type: 17,
    models: 'wan3.0-video,qwen-max',
    enabled: true,
  },
  {
    name: 'a built-in MiniMax channel with only Hailuo video models',
    type: 35,
    models: 'MiniMax-H3,MiniMax-H3-Max',
    enabled: false,
  },
  {
    name: 'a built-in MiniMax channel with sync image and video models',
    type: 35,
    models: 'MiniMax-H3,minimax-h3-image',
    enabled: true,
  },
  {
    name: 'a built-in VolcEngine channel with seedream image and seedance video',
    type: 45,
    models: 'doubao-seedream-4.0,doubao-seedance-2.0-mini',
    enabled: true,
  },
  {
    name: 'a built-in VolcEngine channel with only seedance video models',
    type: 45,
    models: 'doubao-seedance-2.0-mini',
    enabled: false,
  },
  { name: 'a SunoAPI channel', type: 36, models: 'chirp-v3', enabled: false },
  {
    name: 'a pure task plugin channel (qihu360-media)',
    type: 61,
    plugin: 'qihu360-media',
    models: 'wan3.0-video,doubao-seedream-5.5',
    enabled: false,
  },
  {
    name: 'an audio-only relay plugin channel (dashscope-extra)',
    type: 61,
    plugin: 'dashscope-extra',
    models: 'qwen3-tts-flash',
    enabled: false,
  },
  {
    name: 'a hybrid plugin channel with a testable relay model',
    type: 61,
    plugin: 'h100-cluster',
    models: 'ltx-2.3,flux3',
    enabled: true,
  },
  {
    name: 'a hybrid plugin channel configured with only task models',
    type: 61,
    plugin: 'h100-cluster',
    models: 'ltx-2.3',
    enabled: false,
  },
  {
    name: 'a hybrid plugin channel whose testable route is toggled off',
    type: 61,
    plugin: 'h100-cluster',
    models: 'flux3',
    settings: JSON.stringify({
      plugin_routes: { '/v1/images/generations|flux3': false },
    }),
    enabled: false,
  },
  {
    name: 'a regex-routed plugin channel with default_enabled=false toggled on',
    type: 61,
    plugin: 'regex-optin-provider',
    models: 'gemini-2.5-pro',
    settings: JSON.stringify({
      plugin_routes: {
        '/v1/chat/completions|re:^gemini-,deepseek-r1(preview)': true,
      },
    }),
    enabled: true,
  },
  {
    name: 'a literal model with parentheses on a plugin route toggled on',
    type: 61,
    plugin: 'regex-optin-provider',
    models: 'deepseek-r1(preview)',
    settings: JSON.stringify({
      plugin_routes: {
        '/v1/chat/completions|re:^gemini-,deepseek-r1(preview)': true,
      },
    }),
    enabled: true,
  },
  {
    name: 'a plugin channel for an admin without bind permission',
    type: 61,
    plugin: 'qihu360-media',
    models: 'wan3.0-video',
    admin: true,
    enabled: true,
  },
])(
  '"Test Connection" availability follows whether $name supports testing',
  async (item: {
    type: number
    plugin?: string
    models: string
    settings?: string
    admin?: boolean
    enabled: boolean
  }) => {
    if (item.admin) {
      useAuthStore.setState({
        auth: {
          ...originalAuth,
          user: {
            id: 2,
            username: 'admin',
            role: ROLE.ADMIN,
            permissions: {
              admin_permissions: {
                channel: { read: true, operate: true },
              },
            },
          },
        },
      })
    }
    const channel: Channel = channelSchema.parse({
      id: 3,
      name: 'Channel',
      type: item.type,
      key: '',
      status: 1,
      created_time: 1,
      test_time: 0,
      response_time: 0,
      balance_updated_time: 0,
      models: item.models,
      setting: item.plugin
        ? JSON.stringify({ task_plugin_key: item.plugin })
        : '',
      settings: item.settings ?? '',
    })
    const user = userEvent.setup()
    render(
      <QueryClientProvider client={new QueryClient()}>
        <ChannelsProvider>
          <TooltipProvider>
            <DataTableRowActions row={{ original: channel } as Row<Channel>} />
          </TooltipProvider>
        </ChannelsProvider>
      </QueryClientProvider>
    )
    if (item.plugin && !item.admin) {
      await vi.waitFor(() =>
        expect(api.get).toHaveBeenCalledWith('/api/task_plugin_options')
      )
    }

    const testButton = screen.getByRole('button', { name: 'Test Connection' })
    await vi.waitFor(() => {
      if (item.enabled) {
        expect(testButton).toBeEnabled()
      } else {
        expect(testButton).toBeDisabled()
      }
    })

    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    const menuItem = await screen.findByRole('menuitem', {
      name: 'Test Connection',
    })
    expect(menuItem).toBeVisible()
    if (item.enabled) {
      expect(menuItem).not.toHaveAttribute('aria-disabled', 'true')
      expect(
        screen.queryByText('This channel does not support connection testing')
      ).not.toBeInTheDocument()
    } else {
      expect(menuItem).toHaveAttribute('aria-disabled', 'true')
      expect(
        await screen.findByText(
          'This channel does not support connection testing'
        )
      ).toBeVisible()
    }
  }
)

test('handleTestChannel surfaces channel_test_not_supported distinctly', async () => {
  const onComplete = vi.fn()
  await handleTestChannel(3, { silent: true }, onComplete)
  expect(onComplete).toHaveBeenCalledWith(
    false,
    undefined,
    'Channel test is not supported',
    'channel_test_not_supported'
  )
})

test('Test Connection stays enabled when /api/task_plugin_options fails so the server decides', async () => {
  vi.mocked(api.get).mockRejectedValueOnce(new Error('network error'))
  const channel: Channel = channelSchema.parse({
    id: 3,
    name: 'Hybrid Channel',
    type: 61,
    key: '',
    status: 1,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    models: 'flux3',
    setting: JSON.stringify({ task_plugin_key: 'h100-cluster' }),
  })
  render(
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false } } })
      }
    >
      <ChannelsProvider>
        <TooltipProvider>
          <DataTableRowActions row={{ original: channel } as Row<Channel>} />
        </TooltipProvider>
      </ChannelsProvider>
    </QueryClientProvider>
  )
  await vi.waitFor(() =>
    expect(api.get).toHaveBeenCalledWith('/api/task_plugin_options')
  )
  expect(screen.getByRole('button', { name: 'Test Connection' })).toBeEnabled()
})

test('row actions enforce channel:write and channel:operate permission gates independently', async () => {
  const channel: Channel = channelSchema.parse({
    id: 3,
    name: 'OpenAI Channel',
    type: 1,
    key: '',
    status: 1,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    models: 'gpt-4o',
  })
  const user = userEvent.setup()

  // Read-only admin: both write and operate controls are disabled.
  useAuthStore.setState({
    auth: {
      ...originalAuth,
      user: {
        id: 2,
        username: 'readonly',
        role: ROLE.ADMIN,
        permissions: {
          admin_permissions: {
            channel: {
              read: true,
              write: false,
              operate: false,
              sensitive_write: false,
            },
          },
        },
      },
    },
  })

  const view = render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <TooltipProvider>
          <DataTableRowActions row={{ original: channel } as Row<Channel>} />
        </TooltipProvider>
      </ChannelsProvider>
    </QueryClientProvider>
  )

  expect(screen.getByRole('button', { name: 'Edit' })).toBeDisabled()
  expect(screen.getByRole('button', { name: 'Test Connection' })).toBeDisabled()
  expect(screen.getByRole('button', { name: 'Disable' })).toBeDisabled()

  await user.click(screen.getByRole('button', { name: 'Open menu' }))
  expect(
    await screen.findByRole('menuitem', { name: 'Test Connection' })
  ).toHaveAttribute('aria-disabled', 'true')
  expect(
    screen.getByRole('menuitem', { name: 'Query Balance' })
  ).toHaveAttribute('aria-disabled', 'true')
  expect(
    screen.getByRole('menuitem', { name: 'Fetch Models' })
  ).toHaveAttribute('aria-disabled', 'true')
  expect(
    screen.getByRole('menuitem', { name: 'Upstream Updates' })
  ).toHaveAttribute('aria-disabled', 'true')
  view.unmount()

  // Writer-only admin: Edit is enabled while operational actions stay disabled.
  useAuthStore.setState({
    auth: {
      ...originalAuth,
      user: {
        id: 3,
        username: 'writer',
        role: ROLE.ADMIN,
        permissions: {
          admin_permissions: {
            channel: {
              read: true,
              write: true,
              operate: false,
              sensitive_write: false,
            },
          },
        },
      },
    },
  })

  render(
    <QueryClientProvider client={new QueryClient()}>
      <ChannelsProvider>
        <TooltipProvider>
          <DataTableRowActions row={{ original: channel } as Row<Channel>} />
        </TooltipProvider>
      </ChannelsProvider>
    </QueryClientProvider>
  )

  expect(screen.getByRole('button', { name: 'Edit' })).toBeEnabled()
  expect(screen.getByRole('button', { name: 'Test Connection' })).toBeDisabled()
  expect(screen.getByRole('button', { name: 'Disable' })).toBeDisabled()
})
