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
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, test, vi } from 'vitest'

import type { ApiKey } from '../../types'

const { createInstance } = await import('i18next')
const { I18nextProvider, initReactI18next } = await import('react-i18next')
const { QueryClient, QueryClientProvider } =
  await import('@tanstack/react-query')
const { api } = await import('@/lib/api')
const { useAuthStore } = await import('@/stores/auth-store')
const { ApiKeysProvider } = await import('../api-keys-provider')
const { ApiKeysMutateDrawer } = await import('../api-keys-mutate-drawer')

const i18n = createInstance()
await i18n.use(initReactI18next).init({
  lng: 'en',
  fallbackLng: 'en',
  interpolation: {
    escapeValue: false,
  },
  resources: {
    en: { translation: {} },
    zhCN: { translation: {} },
    zhTW: { translation: {} },
  },
})

type ApiMethod = (url: string, data?: unknown) => Promise<{ data: unknown }>
type MockableApi = {
  get: ApiMethod
  post: ApiMethod
}
type RenderedDrawer = {
  queryClient: InstanceType<typeof QueryClient>
}

const apiClient = api as unknown as MockableApi
const originalGet = apiClient.get
const originalPost = apiClient.post
let renderedDrawer: RenderedDrawer | null = null

function installApiFixtures(createdPayloads: Array<Record<string, unknown>>) {
  apiClient.get = async (url) => {
    switch (url) {
      case '/api/status':
        return { data: { data: { default_use_auto_group: true } } }
      case '/api/user/models':
        return { data: { success: true, data: [] } }
      case '/api/user/self/groups':
        return {
          data: {
            success: true,
            data: {
              auto: { desc: 'Automatic routing', ratio: 'auto' },
              default: { desc: 'Standard access', ratio: 1 },
              vip: { desc: 'Priority access', ratio: 2 },
            },
          },
        }
      case '/api/token/auto-groups':
        return {
          data: {
            success: true,
            data: { groups: ['vip', 'default'], max_count: 3 },
          },
        }
      default:
        throw new Error(`Unexpected GET ${url}`)
    }
  }
  apiClient.post = async (url, data) => {
    expect(url).toBe('/api/token/')
    expect(data && typeof data === 'object').toBeTruthy()
    createdPayloads.push(data as Record<string, unknown>)
    return { data: { success: true, data: {} } }
  }
}

async function renderCreateDrawer(): Promise<void> {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const freshAt = Date.now() + 60_000
  queryClient.setQueryData(
    ['status'],
    { default_use_auto_group: true },
    { updatedAt: freshAt }
  )
  queryClient.setQueryData(
    ['user-models'],
    { success: true, data: [] },
    { updatedAt: freshAt }
  )
  queryClient.setQueryData(
    ['user-groups'],
    {
      success: true,
      data: {
        auto: { desc: 'Automatic routing', ratio: 'auto' },
        default: { desc: 'Standard access', ratio: 1 },
        vip: { desc: 'Priority access', ratio: 2 },
      },
    },
    { updatedAt: freshAt }
  )
  queryClient.setQueryData(
    ['token-auto-groups'],
    {
      success: true,
      data: { groups: ['vip', 'default'], max_count: 3 },
    },
    { updatedAt: freshAt }
  )
  renderedDrawer = { queryClient }

  render(
    <QueryClientProvider client={queryClient}>
      <I18nextProvider i18n={i18n}>
        <ApiKeysProvider>
          <ApiKeysMutateDrawer open onOpenChange={() => undefined} />
        </ApiKeysProvider>
      </I18nextProvider>
    </QueryClientProvider>
  )
  await waitFor(
    () => {
      const saveButton = findButton('Save changes', false)
      expect(saveButton).toBeEnabled()
    },
    { timeout: 1500 }
  )
}

function findButton(text: string, required: true): HTMLButtonElement
function findButton(text: string, required: false): HTMLButtonElement | null
function findButton(text: string, required = true): HTMLButtonElement | null {
  const button = screen
    .queryAllByRole<HTMLButtonElement>('button')
    .find((candidate) => candidate.textContent?.includes(text))
  if (required && !button) {
    throw new Error(`Expected button containing "${text}"`)
  }
  return button ?? null
}

function getControlByLabel(
  labelText: 'Name' | 'Quantity' | 'Quota (USD)'
): HTMLInputElement
function getControlByLabel(labelText: 'Group'): HTMLButtonElement
function getControlByLabel(labelText: 'Auto group order'): HTMLElement
function getControlByLabel(labelText: string): HTMLElement {
  const label = [...document.querySelectorAll<HTMLLabelElement>('label')].find(
    (candidate) => candidate.textContent?.trim() === labelText
  )
  if (!label) {
    throw new Error(`Expected label "${labelText}"`)
  }

  const control =
    label.control ??
    label
      .closest('[data-slot="form-item"]')
      ?.querySelector<HTMLElement>(
        '[data-slot="form-control"], input, textarea, button[role="combobox"], [role="group"]'
      )
  if (!control) {
    throw new Error(`Expected control for label "${labelText}"`)
  }
  return control
}

function changeInput(input: HTMLInputElement, value: string): void {
  fireEvent.input(input, { target: { value } })
}

function selectComboboxOption(
  trigger: HTMLButtonElement,
  optionDescription: string
): void {
  fireEvent.click(trigger)
  const option = [
    ...document.querySelectorAll<HTMLElement>('[data-slot="command-item"]'),
  ].find((candidate) => candidate.textContent?.includes(optionDescription))
  if (!option) {
    throw new Error(`Expected option containing "${optionDescription}"`)
  }
  fireEvent.click(option)
}

afterEach(async () => {
  apiClient.get = originalGet
  apiClient.post = originalPost
  useAuthStore.getState().auth.reset('idle')
  await i18n.changeLanguage('en')
  localStorage.clear()
  if (renderedDrawer) {
    renderedDrawer.queryClient.clear()
    renderedDrawer = null
  }
})

describe('API keys mutate drawer Auto group integration', () => {
  test('inherits the root Auto order and sends an empty override for every batch-created key', async () => {
    const createdPayloads: Array<Record<string, unknown>> = []
    installApiFixtures(createdPayloads)
    await renderCreateDrawer()

    const groupTrigger = getControlByLabel('Group')
    expect(groupTrigger.textContent?.includes('auto')).toBe(true)
    expect(
      document.body.textContent?.includes(
        'Using the complete global Auto order (2 groups)'
      )
    ).toBe(true)
    expect(
      [
        ...document.querySelectorAll('[data-slot="global-auto-order-name"]'),
      ].map((item) => item.textContent)
    ).toEqual(['vip', 'default'])
    expect(findButton('Restore global Auto', true).disabled).toBe(true)

    changeInput(getControlByLabel('Name'), 'batch')
    changeInput(getControlByLabel('Quantity'), '2')
    fireEvent.click(findButton('Save changes', true))
    await waitFor(() => expect(createdPayloads).toHaveLength(2))

    expect(createdPayloads.length).toBe(2)
    expect(createdPayloads[0]?.name).toBe('batch')
    for (const payload of createdPayloads) {
      expect(payload.group).toBe('auto')
      expect(payload.auto_groups).toEqual([])
      expect(payload.cross_group_retry).toBe(true)
    }
  })

  test('reverts a concrete group back to Follow user group and sends an empty group', async () => {
    const createdPayloads: Array<Record<string, unknown>> = []
    installApiFixtures(createdPayloads)
    await renderCreateDrawer()

    const groupTrigger = getControlByLabel('Group')
    selectComboboxOption(groupTrigger, 'Priority access')
    selectComboboxOption(groupTrigger, 'Follow user group')
    expect(groupTrigger.textContent?.includes('Follow user group')).toBe(true)

    changeInput(getControlByLabel('Name'), 'inherit')
    fireEvent.click(findButton('Save changes', true))
    await waitFor(() => expect(createdPayloads).toHaveLength(1))
    expect(createdPayloads[0]?.group).toBe('')
  })

  test('preserves an unsaved custom order and mode after Auto to ordinary to Auto changes', async () => {
    const createdPayloads: Array<Record<string, unknown>> = []
    installApiFixtures(createdPayloads)
    await renderCreateDrawer()

    const autoOrderControl = getControlByLabel('Auto group order')
    const addGroupTrigger = autoOrderControl.querySelector<HTMLButtonElement>(
      'button[role="combobox"]'
    )
    if (!addGroupTrigger) {
      throw new Error('Expected Auto group order combobox')
    }
    selectComboboxOption(addGroupTrigger, 'Priority access')

    expect(
      document.querySelector('button[aria-label="Remove vip"]')
    ).toBeTruthy()
    expect(document.body.textContent?.includes('1 / 3 groups selected')).toBe(
      true
    )
    expect(findButton('Restore global Auto', true).disabled).toBe(false)

    const groupTrigger = getControlByLabel('Group')
    selectComboboxOption(groupTrigger, 'Standard access')
    expect(document.querySelector('button[aria-label="Remove vip"]')).toBe(null)
    selectComboboxOption(groupTrigger, 'Automatic routing')

    expect(
      document.querySelector('button[aria-label="Remove vip"]')
    ).toBeTruthy()
    expect(document.body.textContent?.includes('1 / 3 groups selected')).toBe(
      true
    )
    expect(findButton('Restore global Auto', true).disabled).toBe(false)

    changeInput(getControlByLabel('Name'), 'custom')
    fireEvent.click(findButton('Save changes', true))
    await waitFor(() => expect(createdPayloads).toHaveLength(1))
    expect(createdPayloads[0]?.auto_groups).toEqual(['vip'])
  })
})

describe('API key expiry across editing sessions', () => {
  test.each(['close', 'save'] as const)(
    'keeps an uncached key non-expiring after %s of a key with an expiry',
    async (finish) => {
      installApiFixtures([])
      const first: ApiKey = {
        id: 1,
        name: 'expiring',
        key: '',
        status: 1,
        remain_quota: 0,
        used_quota: 0,
        unlimited_quota: true,
        expired_time: 2000000000,
        created_time: 1,
        accessed_time: 0,
        group: 'default',
        auto_groups: [],
        cross_group_retry: false,
        model_limits_enabled: false,
        model_limits: '',
        allow_ips: '',
        allow_user_quota_query: true,
      }
      const second = { ...first, id: 2, name: 'non-expiring', expired_time: -1 }
      let resolveDetail!: (value: { data: unknown }) => void
      const detail = new Promise<{ data: unknown }>((resolve) => {
        resolveDetail = resolve
      })
      const getFixture = apiClient.get
      const get = vi.spyOn(apiClient, 'get').mockImplementation((url) => {
        if (url === '/api/token/1') {
          return Promise.resolve({ data: { success: true, data: first } })
        }
        if (url === '/api/token/2') return detail
        return getFixture(url)
      })
      const put = vi
        .spyOn(api, 'put')
        .mockResolvedValue({ data: { success: true } })
      const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false } },
      })
      renderedDrawer = { queryClient }
      const close = vi.fn()
      const tree = (currentRow: ApiKey, open: boolean) => (
        <QueryClientProvider client={queryClient}>
          <I18nextProvider i18n={i18n}>
            <ApiKeysProvider>
              <ApiKeysMutateDrawer
                open={open}
                currentRow={currentRow}
                onOpenChange={close}
              />
            </ApiKeysProvider>
          </I18nextProvider>
        </QueryClientProvider>
      )
      const view = render(tree(first, true))
      await waitFor(() =>
        expect(findButton('Save changes', true)).toBeEnabled()
      )
      await waitFor(() => expect(screen.getByLabelText('Time')).toBeEnabled())

      if (finish === 'save') {
        fireEvent.click(findButton('Save changes', true))
        await waitFor(() => expect(put).toHaveBeenCalled())
        expect(put.mock.calls[0][1]).toMatchObject({
          id: 1,
          expired_time: 2000000000,
        })
        expect(put.mock.calls[0][1]).not.toHaveProperty('remain_quota')
      } else {
        fireEvent.click(screen.getAllByRole('button', { name: 'Close' })[0])
      }
      await waitFor(() => expect(close.mock.calls[0]?.[0]).toBe(false))
      view.rerender(tree(first, false))
      await waitFor(() =>
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
      )
      view.rerender(tree(second, true))
      await waitFor(() => expect(get).toHaveBeenCalledWith('/api/token/2'))
      expect(findButton('Save changes', true)).toBeDisabled()
      await act(async () =>
        resolveDetail({ data: { success: true, data: second } })
      )
      await waitFor(() =>
        expect(findButton('Save changes', true)).toBeEnabled()
      )
      expect(
        screen.getByRole('button', { name: 'Never expires' })
      ).toBeVisible()
      expect(screen.getByLabelText('Time')).toBeDisabled()
      fireEvent.click(findButton('Save changes', true))
      await waitFor(() =>
        expect(put).toHaveBeenLastCalledWith(
          '/api/token/',
          expect.objectContaining({ id: 2, expired_time: -1 })
        )
      )
    }
  )

  test.each(['Never', 'Clear'])(
    'submits a non-expiring key when its date is cleared with %s',
    async (action) => {
      const payloads: Array<Record<string, unknown>> = []
      installApiFixtures(payloads)
      await renderCreateDrawer()
      changeInput(getControlByLabel('Name'), 'no-expiry')
      fireEvent.click(screen.getByRole('button', { name: '1 Month' }))
      expect(screen.getByLabelText('Time')).toBeEnabled()
      fireEvent.click(screen.getByRole('button', { name: action }))
      expect(
        screen.getByRole('button', { name: 'Never expires' })
      ).toBeVisible()
      expect(screen.getByLabelText('Time')).toBeDisabled()
      fireEvent.click(findButton('Save changes', true))
      await waitFor(() => expect(payloads).toHaveLength(1))
      expect(payloads[0]?.expired_time).toBe(-1)
    }
  )
})

describe('API keys mutate drawer user quota query switch', () => {
  test('sends false for a new key after the switch, which starts on, is turned off', async () => {
    const createdPayloads: Array<Record<string, unknown>> = []
    installApiFixtures(createdPayloads)
    await renderCreateDrawer()

    fireEvent.click(findButton('Advanced Settings', true))
    const quotaQuerySwitch = await screen.findByRole('switch', {
      name: 'Allow querying user quota',
    })
    expect(quotaQuerySwitch).toBeChecked()
    fireEvent.click(quotaQuerySwitch)
    expect(quotaQuerySwitch).not.toBeChecked()

    changeInput(getControlByLabel('Name'), 'no-user-quota')
    fireEvent.click(findButton('Save changes', true))
    await waitFor(() => expect(createdPayloads).toHaveLength(1))
    expect(createdPayloads[0]?.allow_user_quota_query).toBe(false)
  })
})

describe('API keys mutate drawer finite quota baseline', () => {
  test('omits remain_quota when untouched against fresh detail and sends remain_quota when restored to stale row value', async () => {
    installApiFixtures([])
    const staleRow: ApiKey = {
      id: 9,
      name: 'active-key',
      key: '',
      status: 1,
      remain_quota: 500_000,
      used_quota: 0,
      unlimited_quota: false,
      expired_time: -1,
      created_time: 1,
      accessed_time: 0,
      group: 'default',
      auto_groups: [],
      cross_group_retry: false,
      model_limits_enabled: false,
      model_limits: '',
      allow_ips: '',
      allow_user_quota_query: true,
    }
    const freshDetail: ApiKey = {
      ...staleRow,
      remain_quota: 400_000,
    }
    const getFixture = apiClient.get
    vi.spyOn(apiClient, 'get').mockImplementation((url) => {
      if (url === '/api/token/9') {
        return Promise.resolve({ data: { success: true, data: freshDetail } })
      }
      return getFixture(url)
    })
    const put = vi
      .spyOn(api, 'put')
      .mockResolvedValue({ data: { success: true } })

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    renderedDrawer = { queryClient }
    const close = vi.fn()
    render(
      <QueryClientProvider client={queryClient}>
        <I18nextProvider i18n={i18n}>
          <ApiKeysProvider>
            <ApiKeysMutateDrawer
              open
              onOpenChange={close}
              currentRow={staleRow}
            />
          </ApiKeysProvider>
        </I18nextProvider>
      </QueryClientProvider>
    )

    await waitFor(() => expect(findButton('Save changes', true)).toBeEnabled())
    changeInput(getControlByLabel('Name'), 'active-key-renamed')
    fireEvent.click(findButton('Save changes', true))
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1))
    expect(put.mock.calls[0][1]).not.toHaveProperty('remain_quota')

    await waitFor(() => expect(findButton('Save changes', true)).toBeEnabled())
    // Now user explicitly edits quota back to staleRow's $1.00 (500,000 units): must send remain_quota.
    changeInput(getControlByLabel('Quota (USD)'), '1')
    fireEvent.click(findButton('Save changes', true))
    await waitFor(() => expect(put).toHaveBeenCalledTimes(2))
    expect(put.mock.calls[1][1]).toMatchObject({
      id: 9,
      remain_quota: 500_000,
    })
  })
})

describe('API keys mutate drawer group model coverage preview', () => {
  test('queries group-scoped models across auto, custom auto groups, concrete group, and Follow user group with zhCN/zhTW formatting', async () => {
    useAuthStore.getState().auth.setUser({
      id: 7,
      username: 'alice',
      role: 1,
      group: 'default',
    })
    const requestedModelGroups: Array<string | undefined> = []
    installApiFixtures([])
    const baseGet = apiClient.get
    apiClient.get = async (url, config) => {
      if (url === '/api/user/models') {
        const group = (config as { params?: { group?: string } } | undefined)
          ?.params?.group
        requestedModelGroups.push(group)
        if (group === 'auto') {
          return {
            data: {
              success: true,
              data: [
                'gpt-4o',
                'claude-sonnet-4.6',
                'gemini-2.5-pro',
                'deepseek-r1',
              ],
            },
          }
        }
        if (group === 'vip') {
          return {
            data: {
              success: true,
              data: ['claude-sonnet-4.6', 'o3-pro'],
            },
          }
        }
        if (group === 'default') {
          return {
            data: {
              success: true,
              data: ['gpt-4o'],
            },
          }
        }
      }
      return baseGet(url, config)
    }

    await renderCreateDrawer()

    await waitFor(() => {
      const coverage = document.querySelector(
        '[data-slot="group-model-coverage"]'
      )
      expect(coverage?.textContent).toContain('Covers 4 available models')
    })
    expect(requestedModelGroups).toContain('auto')

    // Switch to concrete group 'vip' -> queries ?group=vip and updates count to 2.
    const groupTrigger = getControlByLabel('Group')
    selectComboboxOption(groupTrigger, 'Priority access')
    await waitFor(() => {
      const coverage = document.querySelector(
        '[data-slot="group-model-coverage"]'
      )
      expect(coverage?.textContent).toContain('Covers 2 available models')
    })
    expect(requestedModelGroups).toContain('vip')

    // Switch to Follow user group -> queries user's own group ('default') and shows 1 model.
    selectComboboxOption(groupTrigger, 'Follow user group')
    await waitFor(() => {
      const coverage = document.querySelector(
        '[data-slot="group-model-coverage"]'
      )
      expect(coverage?.textContent).toContain('Covers 1 available models')
    })
    expect(requestedModelGroups).toContain('default')

    // Switch back to Auto, clear recorded requests, and pick custom Auto order ['vip', 'default'] -> unions both groups (3 unique models, distinct from auto's 4).
    selectComboboxOption(groupTrigger, 'Automatic routing')
    await waitFor(() => {
      expect(
        document.querySelector('[data-slot="group-model-coverage"]')
          ?.textContent
      ).toContain('Covers 4 available models')
    })
    requestedModelGroups.length = 0

    const autoOrderControl = getControlByLabel('Auto group order')
    const addGroupTrigger = autoOrderControl.querySelector<HTMLButtonElement>(
      'button[role="combobox"]'
    )
    if (!addGroupTrigger) {
      throw new Error('Expected Auto group order combobox')
    }
    selectComboboxOption(addGroupTrigger, 'Priority access')
    selectComboboxOption(addGroupTrigger, 'Standard access')
    await waitFor(() => {
      const coverage = document.querySelector(
        '[data-slot="group-model-coverage"]'
      )
      expect(coverage?.textContent).toContain('Covers 3 available models')
    })
    expect(requestedModelGroups).toEqual(
      expect.arrayContaining(['vip', 'default'])
    )
    expect(requestedModelGroups).not.toContain('auto')

    // Removing all custom Auto groups must report 0 models instead of falling back to global 'auto'.
    requestedModelGroups.length = 0
    fireEvent.click(screen.getByRole('button', { name: 'Remove vip' }))
    fireEvent.click(screen.getByRole('button', { name: 'Remove default' }))
    await waitFor(() => {
      const coverage = document.querySelector(
        '[data-slot="group-model-coverage"]'
      )
      expect(coverage?.textContent).toContain('Covers 0 available models')
    })
    expect(requestedModelGroups).not.toContain('auto')

    // Switching UI locale to zhCN and zhTW formats counts via toIntlLocale without throwing.
    await act(async () => {
      await i18n.changeLanguage('zhCN')
    })
    expect(
      document.querySelector('[data-slot="group-model-coverage"]')?.textContent
    ).toContain('0')
    await act(async () => {
      await i18n.changeLanguage('zhTW')
    })
    expect(
      document.querySelector('[data-slot="group-model-coverage"]')?.textContent
    ).toContain('0')
  })

  test('shows restricted model count when editing a key with model_limits', async () => {
    useAuthStore.getState().auth.setUser({
      id: 7,
      username: 'alice',
      role: 1,
      group: 'default',
    })
    installApiFixtures([])
    const limitedKey: ApiKey = {
      id: 21,
      name: 'limited-key',
      key: '',
      status: 1,
      remain_quota: 0,
      used_quota: 0,
      unlimited_quota: true,
      expired_time: -1,
      created_time: 1,
      accessed_time: 0,
      group: 'vip',
      auto_groups: [],
      cross_group_retry: false,
      model_limits_enabled: true,
      model_limits: 'gpt-4o,claude-sonnet-4.6',
      allow_ips: '',
      allow_user_quota_query: true,
    }
    const baseGet = apiClient.get
    apiClient.get = async (url, config) => {
      if (url === '/api/token/21') {
        return { data: { success: true, data: limitedKey } }
      }
      if (url === '/api/user/models') {
        return {
          data: {
            success: true,
            data: ['gpt-4o', 'claude-sonnet-4.6', 'gemini-2.5-pro'],
          },
        }
      }
      return baseGet(url, config)
    }

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    renderedDrawer = { queryClient }
    render(
      <QueryClientProvider client={queryClient}>
        <I18nextProvider i18n={i18n}>
          <ApiKeysProvider>
            <ApiKeysMutateDrawer
              open
              onOpenChange={() => undefined}
              currentRow={limitedKey}
            />
          </ApiKeysProvider>
        </I18nextProvider>
      </QueryClientProvider>
    )

    await waitFor(() => {
      const coverage = document.querySelector(
        '[data-slot="group-model-coverage"]'
      )
      expect(coverage?.textContent).toContain(
        'Group covers 3 models; restricted to 2 selected model(s).'
      )
      expect(coverage).not.toHaveClass('text-destructive')
    })
  })

  test('shows destructive zero-intersection warning when selected model_limits are unavailable in the group', async () => {
    useAuthStore.getState().auth.setUser({
      id: 7,
      username: 'alice',
      role: 1,
      group: 'default',
    })
    installApiFixtures([])
    const mismatchedKey: ApiKey = {
      id: 22,
      name: 'mismatched-key',
      key: '',
      status: 1,
      remain_quota: 0,
      used_quota: 0,
      unlimited_quota: true,
      expired_time: -1,
      created_time: 1,
      accessed_time: 0,
      group: 'default',
      auto_groups: [],
      cross_group_retry: false,
      model_limits_enabled: true,
      model_limits: 'o3-pro',
      allow_ips: '',
      allow_user_quota_query: true,
    }
    const baseGet = apiClient.get
    apiClient.get = async (url, config) => {
      if (url === '/api/token/22') {
        return { data: { success: true, data: mismatchedKey } }
      }
      if (url === '/api/user/models') {
        const group = (config as { params?: { group?: string } } | undefined)
          ?.params?.group
        return {
          data: {
            success: true,
            data:
              group === 'vip'
                ? ['gpt-4o', 'o3-pro']
                : ['gpt-4o', 'claude-sonnet-4.6'],
          },
        }
      }
      return baseGet(url, config)
    }

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    renderedDrawer = { queryClient }
    render(
      <QueryClientProvider client={queryClient}>
        <I18nextProvider i18n={i18n}>
          <ApiKeysProvider>
            <ApiKeysMutateDrawer
              open
              onOpenChange={() => undefined}
              currentRow={mismatchedKey}
            />
          </ApiKeysProvider>
        </I18nextProvider>
      </QueryClientProvider>
    )

    await waitFor(() => {
      const coverage = document.querySelector(
        '[data-slot="group-model-coverage"]'
      )
      expect(coverage?.textContent).toContain(
        'None of the 1 selected model(s) are available in this group (2 group models).'
      )
      expect(coverage).toHaveClass('text-destructive')
    })

    // Switching to 'vip' (which contains o3-pro) clears the destructive warning.
    selectComboboxOption(getControlByLabel('Group'), 'Priority access')
    await waitFor(() => {
      const coverage = document.querySelector(
        '[data-slot="group-model-coverage"]'
      )
      expect(coverage?.textContent).toContain(
        'Group covers 2 models; restricted to 1 selected model(s).'
      )
      expect(coverage).not.toHaveClass('text-destructive')
    })
  })
})

describe('API keys mutate drawer IP whitelist validation and numeric input drafts', () => {
  test('auto-opens collapsed Advanced Settings and shows error when allow_ips is invalid', async () => {
    installApiFixtures([])
    const invalidIpKey: ApiKey = {
      id: 31,
      name: 'bad-ip-key',
      key: '',
      status: 1,
      remain_quota: 0,
      used_quota: 0,
      unlimited_quota: true,
      expired_time: -1,
      created_time: 1,
      accessed_time: 0,
      group: 'default',
      auto_groups: [],
      cross_group_retry: false,
      model_limits_enabled: false,
      model_limits: '',
      allow_ips: '192.168.1.1\n999.999.999.999/33',
      allow_user_quota_query: true,
    }
    const baseGet = apiClient.get
    apiClient.get = async (url, config) => {
      if (url === '/api/token/31') {
        return { data: { success: true, data: invalidIpKey } }
      }
      return baseGet(url, config)
    }
    const put = vi
      .spyOn(api, 'put')
      .mockResolvedValue({ data: { success: true } })

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    renderedDrawer = { queryClient }
    render(
      <QueryClientProvider client={queryClient}>
        <I18nextProvider i18n={i18n}>
          <ApiKeysProvider>
            <ApiKeysMutateDrawer
              open
              onOpenChange={() => undefined}
              currentRow={invalidIpKey}
            />
          </ApiKeysProvider>
        </I18nextProvider>
      </QueryClientProvider>
    )

    await waitFor(() => expect(findButton('Save changes', true)).toBeEnabled())
    expect(
      screen.queryByLabelText('IP Whitelist (supports CIDR)')
    ).not.toBeInTheDocument()

    fireEvent.click(findButton('Save changes', true))

    const ipTextarea = await screen.findByLabelText<HTMLTextAreaElement>(
      'IP Whitelist (supports CIDR)'
    )
    expect(ipTextarea).toBeVisible()
    await waitFor(() => {
      expect(document.body.textContent).toContain(
        'Invalid IP address or CIDR range: 999.999.999.999/33'
      )
    })
    expect(put).not.toHaveBeenCalled()

    fireEvent.change(ipTextarea, {
      target: { value: '10.0.0.0/24\n2001:db8::/32' },
    })
    fireEvent.click(findButton('Save changes', true))

    await waitFor(() => expect(put).toHaveBeenCalledTimes(1))
    expect(put.mock.calls[0]?.[1]).toMatchObject({
      id: 31,
      allow_ips: '10.0.0.0/24\n2001:db8::/32',
    })
  })

  test('allows backspace-clearing Quantity and Quota without snapping back until blur', async () => {
    const createdPayloads: Array<Record<string, unknown>> = []
    installApiFixtures(createdPayloads)
    await renderCreateDrawer()

    const quantityInput = getControlByLabel('Quantity')
    expect(quantityInput.value).toBe('1')

    // Clearing Quantity stays empty while editing instead of snapping back to '1'.
    fireEvent.change(quantityInput, { target: { value: '' } })
    expect(quantityInput.value).toBe('')

    // Blurring while empty restores default '1'.
    fireEvent.blur(quantityInput)
    expect(quantityInput.value).toBe('1')

    // Turn off Unlimited Quota to reveal Quota (USD) input.
    const unlimitedSwitch = screen.getByRole('switch', {
      name: 'Unlimited Quota',
    })
    fireEvent.click(unlimitedSwitch)

    const quotaInput = getControlByLabel('Quota (USD)')
    changeInput(quotaInput, '5')
    expect(quotaInput.value).toBe('5')

    // Backspace-clearing Quota keeps the draft empty while typing a replacement value.
    fireEvent.change(quotaInput, { target: { value: '' } })
    expect(quotaInput.value).toBe('')
    fireEvent.change(quotaInput, { target: { value: '2.5' } })
    expect(quotaInput.value).toBe('2.5')

    // Clearing and blurring restores '0'.
    fireEvent.change(quotaInput, { target: { value: '' } })
    expect(quotaInput.value).toBe('')
    fireEvent.blur(quotaInput)
    expect(quotaInput.value).toBe('0')
  })
})
