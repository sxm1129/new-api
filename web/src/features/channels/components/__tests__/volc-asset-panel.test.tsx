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
import {
  cleanup,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { CHANNEL_TYPE_DOUBAO, CHANNEL_TYPE_VOLCENGINE } from '../../constants'
import { channelsQueryKeys } from '../../lib/channel-actions'
import {
  buildVolcAssetPayload,
  isValidVolcAssetBaseUrl,
  validateVolcAssetDraft,
} from '../../lib/volc-asset'
import { channelSchema, type Channel, type VolcAssetConfig } from '../../types'
import { ChannelsProvider } from '../channels-provider'
import { ChannelMutateDrawer } from '../drawers/channel-mutate-drawer'
import { VolcAssetPanel } from '../drawers/volc-asset-panel'

const originalAuth = useAuthStore.getState().auth
let client: QueryClient

function makeChannel(overrides: Partial<Channel> = {}): Channel {
  return channelSchema.parse({
    id: 45,
    name: 'Volc Ark Channel',
    type: CHANNEL_TYPE_VOLCENGINE,
    key: '',
    status: 1,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    models: 'doubao-seedance-2.0',
    group: 'default',
    base_url: 'https://ark.cn-beijing.volces.com',
    setting: JSON.stringify({
      cost_multiplier: 0.75,
      preserved_key: 'keep-me',
    }),
    settings: JSON.stringify({
      skip_balance_sync: true,
    }),
    ...overrides,
  })
}

function DrawerHarness(props: { currentRow?: Channel }) {
  const [open, setOpen] = useState(true)
  const [router] = useState(() =>
    createRouter({
      routeTree: createRootRoute(),
      history: createMemoryHistory({ initialEntries: ['/'] }),
    })
  )
  return (
    <QueryClientProvider client={client}>
      <RouterContextProvider router={router}>
        <ChannelsProvider>
          <ChannelMutateDrawer
            open={open}
            onOpenChange={setOpen}
            currentRow={props.currentRow}
          />
        </ChannelsProvider>
      </RouterContextProvider>
    </QueryClientProvider>
  )
}

function PanelHarness(props: { channelId?: number; disabled?: boolean }) {
  return (
    <QueryClientProvider client={client}>
      <VolcAssetPanel
        channelId={props.channelId ?? 45}
        disabled={props.disabled ?? false}
      />
    </QueryClientProvider>
  )
}

beforeEach(() => {
  client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  useAuthStore.setState({
    auth: {
      ...originalAuth,
      user: { id: 1, username: 'root', role: ROLE.SUPER_ADMIN },
    },
  })
})

afterEach(() => {
  cleanup()
  client.clear()
  useAuthStore.setState({ auth: originalAuth })
  vi.restoreAllMocks()
})

describe('VolcAsset URL and payload helpers', () => {
  test('only allows clean HTTPS base URLs without credentials, query, or fragment', () => {
    expect(
      isValidVolcAssetBaseUrl('https://ark.cn-beijing.volcengineapi.com')
    ).toBe(true)
    expect(
      isValidVolcAssetBaseUrl('https://proxy.example.com/api/v3/ark/')
    ).toBe(true)

    expect(isValidVolcAssetBaseUrl('')).toBe(false)
    expect(
      isValidVolcAssetBaseUrl('http://ark.cn-beijing.volcengineapi.com')
    ).toBe(false)
    expect(
      isValidVolcAssetBaseUrl(
        'https://user:pass@ark.cn-beijing.volcengineapi.com'
      )
    ).toBe(false)
    expect(
      isValidVolcAssetBaseUrl(
        'https://ark.cn-beijing.volcengineapi.com?Action=List'
      )
    ).toBe(false)
    expect(
      isValidVolcAssetBaseUrl('https://ark.cn-beijing.volcengineapi.com?')
    ).toBe(false)
    expect(
      isValidVolcAssetBaseUrl('https://ark.cn-beijing.volcengineapi.com#')
    ).toBe(false)
    expect(
      isValidVolcAssetBaseUrl(
        'https://ark.cn-beijing.volcengineapi.com#section'
      )
    ).toBe(false)
  })

  test('requires secret_key re-entry in validateVolcAssetDraft when base_url or access_key_id changed', () => {
    const errors = validateVolcAssetDraft(
      {
        base_url: 'https://ark.cn-beijing.volcengineapi.com/',
        access_key_id: 'AK-TEST-001',
        secret_key: '',
        project_name: '',
        default_group: '',
        provider_flavor: '',
      },
      true,
      true
    )
    expect(errors.secret_key).toBe(
      'Secret Key must be re-entered when changing Asset Base URL or Access Key ID'
    )
  })

  test('omits secret_key from payload when blank so saved secrets are preserved', () => {
    const payload = buildVolcAssetPayload({
      base_url: ' https://open.volcengineapi.com ',
      access_key_id: ' AK-TEST-123 ',
      secret_key: '   ',
      project_name: ' default ',
      default_group: ' grp-1 ',
      provider_flavor: 'shanhai',
    })

    expect(payload).toEqual({
      base_url: 'https://open.volcengineapi.com',
      access_key_id: 'AK-TEST-123',
      project_name: 'default',
      default_group: 'grp-1',
      provider_flavor: 'shanhai',
    })
    expect('secret_key' in payload).toBe(false)
  })
})

describe('VolcAssetPanel interactions', () => {
  test('starts collapsed without fetching, loads saved config on expand, and keeps secret_key empty on save', async () => {
    const savedConfig: VolcAssetConfig = {
      configured: true,
      base_url: 'https://open.volcengineapi.com',
      access_key_id: 'AK-TEST-001',
      has_secret_key: true,
      project_name: 'default',
      default_group: 'grp-prod',
      provider_flavor: 'volcengine',
      updated_time: 1_700_000_000,
    }
    const getSpy = vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: savedConfig },
    })
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({
      data: {
        success: true,
        data: { ...savedConfig, default_group: 'grp-updated' },
      },
    })

    const user = userEvent.setup()
    render(<PanelHarness channelId={45} />)

    const trigger = screen.getByRole('button', {
      name: /Volcengine Asset Library/,
    })
    expect(trigger).toHaveAttribute('aria-expanded', 'false')
    expect(getSpy).not.toHaveBeenCalled()

    await user.click(trigger)
    expect(trigger).toHaveAttribute('aria-expanded', 'true')
    await waitFor(() =>
      expect(getSpy).toHaveBeenCalledWith(
        '/api/channel/45/volc-asset',
        expect.objectContaining({ signal: expect.any(AbortSignal) })
      )
    )

    const baseUrlInput = await screen.findByLabelText(/Asset Base URL/)
    expect(baseUrlInput).toHaveValue('https://open.volcengineapi.com')
    expect(baseUrlInput).toHaveAttribute(
      'placeholder',
      'https://ark.cn-beijing.volcengineapi.com'
    )
    expect(baseUrlInput).toHaveAttribute('maxlength', '255')
    expect(baseUrlInput).toHaveAttribute('aria-required', 'true')
    const accessKeyInput = screen.getByLabelText(/Access Key ID/)
    expect(accessKeyInput).toHaveValue('AK-TEST-001')
    expect(accessKeyInput).toHaveAttribute('maxlength', '255')
    expect(accessKeyInput).toHaveAttribute('aria-required', 'true')
    expect(screen.getByLabelText(/^Secret Key$/)).toHaveValue('')
    expect(screen.getByText('Configured')).toBeVisible()
    expect(screen.getByText('Saved')).toBeVisible()

    const defaultGroupInput = screen.getByLabelText('Default Group')
    await user.clear(defaultGroupInput)
    await user.type(defaultGroupInput, 'grp-updated')
    expect(screen.getByText('Unsaved')).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Save Asset Config' }))

    await waitFor(() => expect(putSpy).toHaveBeenCalled())
    const [putUrl, putBody] = putSpy.mock.calls[0]
    expect(putUrl).toBe('/api/channel/45/volc-asset')
    expect(putBody).toEqual({
      base_url: 'https://open.volcengineapi.com',
      access_key_id: 'AK-TEST-001',
      project_name: 'default',
      default_group: 'grp-updated',
      provider_flavor: 'volcengine',
    })
    expect(putBody).not.toHaveProperty('secret_key')
  })

  test('validates required fields on initial setup, sends new secret_key, and clears input after save', async () => {
    const emptyConfig: VolcAssetConfig = {
      configured: false,
      base_url: '',
      access_key_id: '',
      has_secret_key: false,
      project_name: '',
      default_group: '',
      provider_flavor: '',
      updated_time: 0,
    }
    vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: emptyConfig },
    })
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({
      data: {
        success: true,
        data: {
          configured: true,
          base_url: 'https://open.volcengineapi.com',
          access_key_id: 'AK-TEST-NEW',
          has_secret_key: true,
          project_name: 'proj-a',
          default_group: '',
          provider_flavor: '',
          updated_time: 1_700_000_123,
        },
      },
    })

    const user = userEvent.setup()
    render(<PanelHarness channelId={54} />)

    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    await screen.findByLabelText(/Asset Base URL/)

    await user.click(screen.getByRole('button', { name: 'Save Asset Config' }))
    expect(screen.getByText('Base URL is required')).toBeVisible()
    expect(screen.getByText('Access Key ID is required')).toBeVisible()
    expect(screen.getByText('Secret Key is required')).toBeVisible()
    expect(screen.getByLabelText(/Asset Base URL/)).toHaveAttribute(
      'aria-invalid',
      'true'
    )
    expect(putSpy).not.toHaveBeenCalled()

    await user.type(
      screen.getByLabelText(/Asset Base URL/),
      'http://insecure.example.com'
    )
    await user.click(screen.getByRole('button', { name: 'Save Asset Config' }))
    expect(
      screen.getByText(
        'Base URL must be a valid HTTPS URL without credentials, query, or fragment'
      )
    ).toBeVisible()
    expect(putSpy).not.toHaveBeenCalled()

    const urlInput = screen.getByLabelText(/Asset Base URL/)
    await user.clear(urlInput)
    await user.type(urlInput, 'https://open.volcengineapi.com')
    await user.type(screen.getByLabelText(/Access Key ID/), 'AK-TEST-NEW')
    await user.type(screen.getByLabelText(/Secret Key/), 'SK-TEST-NEW')
    await user.type(screen.getByLabelText('Project Name'), 'proj-a')

    await user.click(screen.getByRole('button', { name: 'Save Asset Config' }))

    await waitFor(() => expect(putSpy).toHaveBeenCalled())
    expect(putSpy.mock.calls[0]?.[1]).toEqual({
      base_url: 'https://open.volcengineapi.com',
      access_key_id: 'AK-TEST-NEW',
      secret_key: 'SK-TEST-NEW',
      project_name: 'proj-a',
      default_group: '',
      provider_flavor: '',
    })
    await waitFor(() =>
      expect(screen.getByLabelText(/^Secret Key$/)).toHaveValue('')
    )
  })

  test('tests connectivity and clears saved configuration through ConfirmDialog', async () => {
    const savedConfig: VolcAssetConfig = {
      configured: true,
      base_url: 'https://open.volcengineapi.com',
      access_key_id: 'AK-TEST-001',
      has_secret_key: true,
      project_name: 'default',
      default_group: 'grp-1',
      provider_flavor: 'shanhai',
      updated_time: 1_700_000_000,
    }
    vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: savedConfig },
    })
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({
      data: {
        success: true,
        data: {
          ok: true,
          latency_ms: 142,
          message: 'VolcAsset connectivity verified',
        },
      },
    })
    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({
      data: { success: true },
    })

    const user = userEvent.setup()
    render(<PanelHarness channelId={45} />)

    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    await screen.findByDisplayValue('AK-TEST-001')

    await user.click(screen.getByRole('button', { name: 'Test Connection' }))
    await waitFor(() =>
      expect(postSpy).toHaveBeenCalledWith(
        '/api/channel/45/volc-asset/test',
        {
          base_url: 'https://open.volcengineapi.com',
          access_key_id: 'AK-TEST-001',
          project_name: 'default',
          default_group: 'grp-1',
          provider_flavor: 'shanhai',
        },
        expect.anything()
      )
    )
    expect(
      await screen.findByText(
        /Asset library connection test succeeded.*VolcAsset connectivity verified.*142 ms/
      )
    ).toBeVisible()

    await user.click(screen.getByRole('button', { name: 'Clear' }))
    const dialog = await screen.findByRole('alertdialog')
    expect(
      within(dialog).getByText('Clear Asset Library Configuration')
    ).toBeVisible()
    await user.click(within(dialog).getByRole('button', { name: 'Clear' }))

    await waitFor(() =>
      expect(deleteSpy).toHaveBeenCalledWith(
        '/api/channel/45/volc-asset',
        expect.anything()
      )
    )
    await waitFor(() =>
      expect(screen.getByLabelText(/Asset Base URL/)).toHaveValue('')
    )
    expect(
      screen.queryByRole('button', { name: 'Clear' })
    ).not.toBeInTheDocument()
  })

  test('retries after load failure and skips fetching when sensitive settings are locked', async () => {
    const getSpy = vi.spyOn(api, 'get')
    const user = userEvent.setup()

    const { unmount } = render(<PanelHarness channelId={45} disabled />)
    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    expect(getSpy).not.toHaveBeenCalled()
    expect(
      screen.getByText(
        'Sensitive channel edit permission is required to view or manage Volcengine Asset Library credentials.'
      )
    ).toBeVisible()
    unmount()

    let failedOnce = false
    getSpy.mockImplementation(async () => {
      if (!failedOnce) {
        failedOnce = true
        throw new Error('Network unavailable')
      }
      return {
        data: {
          success: true,
          data: {
            configured: false,
            base_url: '',
            access_key_id: '',
            has_secret_key: false,
            project_name: '',
            default_group: '',
            provider_flavor: '',
            updated_time: 0,
          },
        },
      }
    })

    render(<PanelHarness channelId={45} />)
    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    expect(
      await screen.findByText('Failed to load asset library configuration')
    ).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByLabelText(/Asset Base URL/)).toBeVisible()
  })

  test('preserves dirty draft across collapse/re-expand and query invalidation', async () => {
    const savedConfig: VolcAssetConfig = {
      configured: true,
      base_url: 'https://ark.cn-beijing.volcengineapi.com',
      access_key_id: 'AK-SAVED-1',
      has_secret_key: true,
      project_name: 'default',
      default_group: 'grp-1',
      provider_flavor: 'volcengine',
      updated_time: 1_700_000_000,
    }
    const getSpy = vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: savedConfig },
    })

    const user = userEvent.setup()
    render(<PanelHarness channelId={45} />)

    const trigger = screen.getByRole('button', {
      name: /Volcengine Asset Library/,
    })
    await user.click(trigger)
    const projectInput = await screen.findByLabelText('Project Name')
    expect(projectInput).toHaveValue('default')

    await user.clear(projectInput)
    await user.type(projectInput, 'edited-project')
    expect(screen.getByText('Unsaved')).toBeVisible()

    // Collapse and re-expand triggers refetch; dirty draft must not be overwritten.
    await user.click(trigger)
    expect(screen.getByText('Unsaved')).toBeVisible()
    await user.click(trigger)
    await waitFor(() =>
      expect(getSpy.mock.calls.length).toBeGreaterThanOrEqual(2)
    )
    expect(screen.getByLabelText('Project Name')).toHaveValue('edited-project')

    // Invalidating queries must also keep the dirty draft intact.
    await client.invalidateQueries({ queryKey: channelsQueryKeys.all })
    await waitFor(() =>
      expect(getSpy.mock.calls.length).toBeGreaterThanOrEqual(3)
    )
    expect(screen.getByLabelText('Project Name')).toHaveValue('edited-project')
    expect(screen.getByText('Unsaved')).toBeVisible()
  })

  test('requires re-entering secret_key for both Save and Test when base_url or access_key_id changes', async () => {
    const savedConfig: VolcAssetConfig = {
      configured: true,
      base_url: 'https://ark.cn-beijing.volcengineapi.com',
      access_key_id: 'AK-SAVED-1',
      has_secret_key: true,
      project_name: 'default',
      default_group: '',
      provider_flavor: 'volcengine',
      updated_time: 1_700_000_000,
    }
    vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: savedConfig },
    })
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({
      data: { success: true, data: savedConfig },
    })
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({
      data: { success: true, data: { ok: true, latency_ms: 50 } },
    })

    const user = userEvent.setup()
    render(<PanelHarness channelId={45} />)

    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    const baseUrlInput = await screen.findByLabelText(/Asset Base URL/)

    // Edit base_url (even trailing slash) -> Secret Key becomes required.
    await user.type(baseUrlInput, '/')
    const secretInput = screen.getByLabelText(/Secret Key/)
    expect(secretInput).toHaveAttribute('aria-required', 'true')
    expect(secretInput).toHaveAttribute('placeholder', 'Re-enter Secret Key')

    await user.click(screen.getByRole('button', { name: 'Save Asset Config' }))
    expect(
      screen.getAllByText(
        'Secret Key must be re-entered when changing Asset Base URL or Access Key ID'
      ).length
    ).toBeGreaterThanOrEqual(2)
    expect(putSpy).not.toHaveBeenCalled()

    await user.click(screen.getByRole('button', { name: 'Test Connection' }))
    expect(postSpy).not.toHaveBeenCalled()

    // Entering secret key allows Test Connection to proceed.
    await user.type(secretInput, 'SK-REENTERED')
    await user.click(screen.getByRole('button', { name: 'Test Connection' }))
    await waitFor(() => expect(postSpy).toHaveBeenCalled())
  })

  test('treats data.ok === false as test failure and shows data.message', async () => {
    const savedConfig: VolcAssetConfig = {
      configured: true,
      base_url: 'https://ark.cn-beijing.volcengineapi.com',
      access_key_id: 'AK-SAVED-1',
      has_secret_key: true,
      project_name: 'default',
      default_group: '',
      provider_flavor: 'volcengine',
      updated_time: 1_700_000_000,
    }
    vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: true, data: savedConfig },
    })
    vi.spyOn(api, 'post').mockResolvedValue({
      data: {
        success: true,
        data: { ok: false, latency_ms: 88, message: 'Invalid signature' },
      },
    })

    const user = userEvent.setup()
    render(<PanelHarness channelId={45} />)

    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    await screen.findByDisplayValue('AK-SAVED-1')

    await user.click(screen.getByRole('button', { name: 'Test Connection' }))
    expect(await screen.findByText('Invalid signature')).toBeVisible()
    expect(
      screen.queryByText(/Asset library connection test succeeded/)
    ).not.toBeInTheDocument()
  })
})

describe('ChannelMutateDrawer integration for cost_multiplier, skip_balance_sync, and VolcAssetPanel', () => {
  function mockChannelDrawerApis(channel: Channel) {
    return vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === `/api/channel/${channel.id}`) {
        return { data: { success: true, data: channel } }
      }
      if (url === '/api/task_plugin_options') {
        return { data: { success: true, data: [] } }
      }
      if (url === '/api/request_plugin/instances') {
        return { data: { success: true, data: { instances: [] } } }
      }
      if (url === '/api/channel/models') {
        return { data: { success: true, data: [{ id: channel.models }] } }
      }
      if (url === '/api/channel/default_base_urls') {
        return { data: { success: true, data: {} } }
      }
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default'] } }
      }
      if (url === '/api/prefill_group') {
        return { data: { success: true, data: [] } }
      }
      if (url === `/api/channel/${channel.id}/volc-asset`) {
        return {
          data: {
            success: true,
            data: {
              configured: false,
              base_url: '',
              access_key_id: '',
              has_secret_key: false,
              project_name: '',
              default_group: '',
              provider_flavor: '',
              updated_time: 0,
            },
          },
        }
      }
      throw new Error(`Unexpected GET ${url}`)
    })
  }

  test.each([CHANNEL_TYPE_VOLCENGINE, CHANNEL_TYPE_DOUBAO])(
    'shows VolcAssetPanel in edit mode for channel type %s and keeps channels.settings unpolluted',
    async (channelType) => {
      const channel = makeChannel({ id: channelType, type: channelType })
      mockChannelDrawerApis(channel)
      const putSpy = vi
        .spyOn(api, 'put')
        .mockResolvedValue({ data: { success: true } })

      const user = userEvent.setup()
      render(<DrawerHarness currentRow={channel} />)
      await screen.findByDisplayValue('Volc Ark Channel')

      expect(
        screen.getByRole('button', { name: /Volcengine Asset Library/ })
      ).toBeVisible()

      // Expanding and saving inside VolcAssetPanel must not submit the outer channel form.
      await user.click(
        screen.getByRole('button', { name: /Volcengine Asset Library/ })
      )
      await screen.findByLabelText(/Asset Base URL/)
      await user.type(
        screen.getByLabelText(/Asset Base URL/),
        'https://open.volcengineapi.com'
      )
      await user.type(screen.getByLabelText(/Access Key ID/), 'AK-TEST-ISO')
      await user.type(screen.getByLabelText(/Secret Key/), 'SK-TEST-ISO')
      await user.click(
        screen.getByRole('button', { name: 'Save Asset Config' })
      )
      await waitFor(() =>
        expect(putSpy).toHaveBeenCalledWith(
          `/api/channel/${channelType}/volc-asset`,
          expect.objectContaining({
            base_url: 'https://open.volcengineapi.com',
            access_key_id: 'AK-TEST-ISO',
            secret_key: 'SK-TEST-ISO',
          }),
          expect.anything()
        )
      )
      expect(putSpy).not.toHaveBeenCalledWith(
        '/api/channel/',
        expect.anything(),
        expect.anything()
      )

      putSpy.mockClear()
      await user.click(screen.getByRole('button', { name: 'Update Channel' }))
      await waitFor(() =>
        expect(putSpy).toHaveBeenCalledWith(
          '/api/channel/',
          expect.anything(),
          expect.anything()
        )
      )
      const payload = putSpy.mock.calls.find(
        (call) => call[0] === '/api/channel/'
      )?.[1] as {
        setting?: string
        settings?: string
      }
      if (payload.setting) {
        expect(JSON.parse(payload.setting)).toMatchObject({
          cost_multiplier: 0.75,
          preserved_key: 'keep-me',
        })
      }
      if (payload.settings) {
        const savedSettings = JSON.parse(payload.settings)
        expect(savedSettings).toMatchObject({ skip_balance_sync: true })
        expect(savedSettings).not.toHaveProperty('volc_asset')
      }
    }
  )

  test('hides VolcAssetPanel for non-VolcEngine channels and validates cost_multiplier + toggles skip_balance_sync', async () => {
    const channel = makeChannel({ id: 10, type: 1 })
    mockChannelDrawerApis(channel)
    const putSpy = vi
      .spyOn(api, 'put')
      .mockResolvedValue({ data: { success: true } })

    const user = userEvent.setup()
    render(<DrawerHarness currentRow={channel} />)
    await screen.findByDisplayValue('Volc Ark Channel')

    expect(
      screen.queryByRole('button', { name: /Volcengine Asset Library/ })
    ).not.toBeInTheDocument()

    await user.click(screen.getByRole('tab', { name: /Routing & Mapping/ }))
    const multiplierInput = screen.getByLabelText('Cost Multiplier')
    expect(multiplierInput).toHaveValue('0.75')

    await user.clear(multiplierInput)
    await user.type(multiplierInput, '0')
    await user.click(screen.getByRole('button', { name: 'Update Channel' }))
    expect(
      await screen.findByText(
        'Cost multiplier must be a decimal number between 0.001 and 10000'
      )
    ).toBeVisible()
    expect(putSpy).not.toHaveBeenCalled()

    await user.clear(multiplierInput)
    await user.type(multiplierInput, '0x10')
    await user.click(screen.getByRole('button', { name: 'Update Channel' }))
    expect(
      await screen.findByText(
        'Cost multiplier must be a decimal number between 0.001 and 10000'
      )
    ).toBeVisible()
    expect(putSpy).not.toHaveBeenCalled()

    await user.clear(multiplierInput)
    await user.type(multiplierInput, '1e-308')
    await user.click(screen.getByRole('button', { name: 'Update Channel' }))
    expect(
      await screen.findByText(
        'Cost multiplier must be a decimal number between 0.001 and 10000'
      )
    ).toBeVisible()
    expect(putSpy).not.toHaveBeenCalled()

    await user.clear(multiplierInput)
    await user.type(multiplierInput, '0.05')

    await user.click(screen.getByRole('tab', { name: /Other Settings/ }))
    const skipBalanceToggle = screen.getByRole('switch', {
      name: 'Skip Balance Sync',
    })
    expect(skipBalanceToggle).toBeChecked()
    await user.click(skipBalanceToggle)
    expect(skipBalanceToggle).not.toBeChecked()

    await user.click(screen.getByRole('button', { name: 'Update Channel' }))
    await waitFor(() => expect(putSpy).toHaveBeenCalled())
    const payload = putSpy.mock.calls[0]?.[1] as {
      setting: string
      settings: string
    }
    expect(JSON.parse(payload.setting)).toMatchObject({
      cost_multiplier: 0.05,
      preserved_key: 'keep-me',
    })
    expect(JSON.parse(payload.settings)).not.toHaveProperty('skip_balance_sync')
  })

  test('hides VolcAssetPanel and shows post-save hint in create mode for VolcEngine and Doubao', async () => {
    mockChannelDrawerApis(makeChannel())
    const user = userEvent.setup()
    render(<DrawerHarness />)

    await user.click(screen.getByRole('option', { name: /^VolcEngine / }))
    expect(await screen.findByLabelText(/API Base URL/)).toBeVisible()
    expect(
      screen.queryByRole('button', { name: /Volcengine Asset Library/ })
    ).not.toBeInTheDocument()
    expect(
      screen.getByText(
        'Volcengine Asset Library credentials can be configured after saving this channel.'
      )
    ).toBeVisible()

    await user.click(screen.getByRole('button', { name: 'Change provider' }))
    await user.click(screen.getByRole('option', { name: /^Doubao / }))
    expect(await screen.findByLabelText(/Base URL/)).toBeVisible()
    expect(
      screen.queryByRole('button', { name: /Volcengine Asset Library/ })
    ).not.toBeInTheDocument()
    expect(
      screen.getByText(
        'Volcengine Asset Library credentials can be configured after saving this channel.'
      )
    ).toBeVisible()
  })

  test('isolates VolcAssetPanel Enter key from submitting outer form and prompts ConfirmDialog on unsaved Save or Close', async () => {
    const channel = makeChannel({ id: 45, type: CHANNEL_TYPE_VOLCENGINE })
    mockChannelDrawerApis(channel)
    const putSpy = vi
      .spyOn(api, 'put')
      .mockResolvedValue({ data: { success: true } })

    const user = userEvent.setup()
    render(<DrawerHarness currentRow={channel} />)
    await screen.findByDisplayValue('Volc Ark Channel')

    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    const baseUrlInput = await screen.findByLabelText(/Asset Base URL/)
    await user.type(
      baseUrlInput,
      'https://ark.cn-beijing.volcengineapi.com{Enter}'
    )

    // Pressing Enter inside VolcAssetPanel must NOT submit #channel-form or close the drawer.
    expect(putSpy).not.toHaveBeenCalled()
    expect(screen.getByDisplayValue('Volc Ark Channel')).toBeVisible()
    expect(screen.getByText('Unsaved')).toBeVisible()

    // Clicking Update Channel while VolcAsset has unsaved edits opens ConfirmDialog.
    await user.click(screen.getByRole('button', { name: 'Update Channel' }))
    let dialog = await screen.findByRole('alertdialog')
    expect(
      within(dialog).getByText('Unsaved Asset Library Changes')
    ).toBeVisible()
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }))
    expect(putSpy).not.toHaveBeenCalled()
    expect(screen.getByDisplayValue('Volc Ark Channel')).toBeVisible()

    // Clicking Cancel while VolcAsset has unsaved edits also confirms before discarding.
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    dialog = await screen.findByRole('alertdialog')
    expect(
      within(dialog).getByText('Unsaved Asset Library Changes')
    ).toBeVisible()
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }))
    expect(screen.getByDisplayValue('Volc Ark Channel')).toBeVisible()

    // Confirming Discard & Save Channel submits the outer channel form.
    await user.click(screen.getByRole('button', { name: 'Update Channel' }))
    dialog = await screen.findByRole('alertdialog')
    await user.click(
      within(dialog).getByRole('button', { name: 'Discard & Save Channel' })
    )
    await waitFor(() =>
      expect(putSpy).toHaveBeenCalledWith(
        '/api/channel/',
        expect.objectContaining({ id: 45 }),
        expect.anything()
      )
    )
  })

  test('closes drawer when confirming Discard & Close with unsaved VolcAsset changes', async () => {
    const channel = makeChannel({ id: 45, type: CHANNEL_TYPE_VOLCENGINE })
    mockChannelDrawerApis(channel)

    const user = userEvent.setup()
    render(<DrawerHarness currentRow={channel} />)
    await screen.findByDisplayValue('Volc Ark Channel')

    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    await user.type(
      await screen.findByLabelText(/Asset Base URL/),
      'https://ark.cn-beijing.volcengineapi.com'
    )

    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    const dialog = await screen.findByRole('alertdialog')
    await user.click(
      within(dialog).getByRole('button', { name: 'Discard & Close' })
    )
    await waitFor(() => {
      expect(
        screen.queryByDisplayValue('Volc Ark Channel')
      ).not.toBeInTheDocument()
    })
  })

  test('resets costMultiplierInput when switching directly between channels with equal parsed values', async () => {
    const channelA = makeChannel({
      id: 101,
      type: 1,
      name: 'Channel A',
      setting: JSON.stringify({ cost_multiplier: 0.75 }),
    })
    const channelB = makeChannel({
      id: 102,
      type: 1,
      name: 'Channel B',
      setting: JSON.stringify({ cost_multiplier: 0.75 }),
    })

    vi.spyOn(api, 'get').mockImplementation(async (url) => {
      if (url === '/api/channel/101') {
        return { data: { success: true, data: channelA } }
      }
      if (url === '/api/channel/102') {
        return { data: { success: true, data: channelB } }
      }
      if (url === '/api/task_plugin_options') {
        return { data: { success: true, data: [] } }
      }
      if (url === '/api/request_plugin/instances') {
        return { data: { success: true, data: { instances: [] } } }
      }
      if (url === '/api/channel/models') {
        return { data: { success: true, data: [{ id: 'gpt-4o' }] } }
      }
      if (url === '/api/channel/default_base_urls') {
        return { data: { success: true, data: {} } }
      }
      if (url === '/api/group/') {
        return { data: { success: true, data: ['default'] } }
      }
      if (url === '/api/prefill_group') {
        return { data: { success: true, data: [] } }
      }
      throw new Error(`Unexpected GET ${url}`)
    })

    const user = userEvent.setup()
    const { rerender } = render(<DrawerHarness currentRow={channelA} />)
    await screen.findByDisplayValue('Channel A')

    await user.click(screen.getByRole('tab', { name: /Routing & Mapping/ }))
    const multiplierInput = screen.getByLabelText('Cost Multiplier')
    expect(multiplierInput).toHaveValue('0.75')

    await user.clear(multiplierInput)
    await user.type(multiplierInput, '0.750')
    expect(multiplierInput).toHaveValue('0.750')

    // Switch directly to Channel B without closing the drawer.
    rerender(<DrawerHarness currentRow={channelB} />)
    await screen.findByDisplayValue('Channel B')

    await user.click(screen.getByRole('tab', { name: /Routing & Mapping/ }))
    expect(screen.getByLabelText('Cost Multiplier')).toHaveValue('0.75')
  })

  test('skips VolcAssetPanel invalid inputs during outer form error focus and blocks drawer close while VolcAsset is busy', async () => {
    const channel = makeChannel({ id: 45, type: CHANNEL_TYPE_VOLCENGINE })
    mockChannelDrawerApis(channel)

    let resolveSave!: (value: { data: { success: boolean } }) => void
    const savePromise = new Promise<{ data: { success: boolean } }>(
      (resolve) => {
        resolveSave = resolve
      }
    )
    vi.spyOn(api, 'put').mockReturnValue(savePromise as never)

    const user = userEvent.setup()
    render(<DrawerHarness currentRow={channel} />)
    const nameInput = await screen.findByDisplayValue('Volc Ark Channel')

    // Trigger validation errors inside VolcAssetPanel first.
    await user.click(
      screen.getByRole('button', { name: /Volcengine Asset Library/ })
    )
    await screen.findByLabelText(/Asset Base URL/)
    await user.click(screen.getByRole('button', { name: 'Save Asset Config' }))
    expect(screen.getByLabelText(/Asset Base URL/)).toHaveAttribute(
      'aria-invalid',
      'true'
    )

    // Make outer channel name invalid and click Update Channel; focus must go to outer name input, not VolcAssetPanel.
    await user.clear(nameInput)
    await user.click(screen.getByRole('button', { name: 'Update Channel' }))
    await waitFor(() => expect(document.activeElement).toBe(nameInput))

    // Start a slow VolcAsset save and verify outer Cancel/Update buttons are disabled while busy.
    await user.type(
      screen.getByLabelText(/Asset Base URL/),
      'https://ark.cn-beijing.volcengineapi.com'
    )
    await user.type(screen.getByLabelText(/Access Key ID/), 'AK-BUSY')
    await user.type(screen.getByLabelText(/Secret Key/), 'SK-BUSY')
    await user.click(screen.getByRole('button', { name: 'Save Asset Config' }))

    await waitFor(() => {
      expect(screen.getByRole('button', { name: 'Cancel' })).toBeDisabled()
      expect(
        screen.getByRole('button', { name: 'Update Channel' })
      ).toBeDisabled()
    })

    resolveSave({ data: { success: true } })
    await waitFor(() => {
      expect(screen.getByRole('button', { name: 'Cancel' })).toBeEnabled()
    })
  })
})
