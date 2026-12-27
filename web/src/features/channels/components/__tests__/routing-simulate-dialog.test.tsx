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
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { createInstance } from 'i18next'
import { I18nextProvider, initReactI18next } from 'react-i18next'
import { toast } from 'sonner'
import { afterEach, describe, expect, test, vi } from 'vitest'

import { TooltipProvider } from '@/components/ui/tooltip'
import { api } from '@/lib/api'

import { RoutingSimulateDialog } from '../dialogs/routing-simulate-dialog'

async function createTestI18n(lng = 'en') {
  const instance = createInstance()
  await instance.use(initReactI18next).init({
    lng,
    fallbackLng: 'en',
    resources: {
      en: { translation: {} },
      zhCN: { translation: {} },
      zhTW: { translation: {} },
    },
  })
  return instance
}

function renderSimulator(
  testI18n: Awaited<ReturnType<typeof createTestI18n>>,
  props: {
    availableGroups: string[]
    initialModel?: string
    initialGroup?: string
    sensitiveVisible?: boolean
  }
) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  return render(
    <QueryClientProvider client={queryClient}>
      <TooltipProvider>
        <I18nextProvider i18n={testI18n}>
          <RoutingSimulateDialog
            open
            onOpenChange={() => undefined}
            availableGroups={props.availableGroups}
            initialModel={props.initialModel}
            initialGroup={props.initialGroup}
            sensitiveVisible={props.sensitiveVisible}
          />
        </I18nextProvider>
      </TooltipProvider>
    </QueryClientProvider>
  )
}

afterEach(() => {
  vi.restoreAllMocks()
})

describe('RoutingSimulateDialog', () => {
  test('submits dry-run parameters and renders allowed routing tiers with locale formatting', async () => {
    const getSpy = vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          allowed: true,
          strategy: 'weighted_random',
          user_group: 'default',
          token_group: 'auto',
          effective_group: 'auto',
          model: 'gpt-4o',
          endpoint: '/v1/chat/completions',
          pricing_ready: true,
          self_use_mode: false,
          usable_groups: ['auto', 'default', 'vip'],
          resolved_groups: ['vip', 'default'],
          selected_group: 'default',
          selected_group_ratio: 1.5,
          groups: [
            {
              group: 'vip',
              group_ratio: 2,
              chat_supported: true,
              eligible_count: 0,
              selected: false,
              channels: [],
            },
            {
              group: 'default',
              group_ratio: 1.5,
              chat_supported: true,
              eligible_count: 1200,
              selected: true,
              channels: [
                {
                  id: 101,
                  name: 'openai-primary',
                  tag: '',
                  type: 1,
                  status: 1,
                  priority: 1200,
                  weight: 100,
                  weight_defaulted: false,
                  cost_multiplier: 1.25,
                  group: 'default',
                  response_time: 120,
                  test_time: 0,
                  upstream_model: 'openai/gpt-4o',
                  tier_rank: 1,
                  tier_role: 'primary',
                  estimated_share: 0.75,
                },
                {
                  id: 102,
                  name: 'openai-fallback',
                  tag: '',
                  type: 1,
                  status: 1,
                  priority: 500,
                  weight: 50,
                  weight_defaulted: false,
                  cost_multiplier: 0,
                  group: 'default',
                  response_time: 200,
                  test_time: 0,
                  tier_rank: 2,
                  tier_role: 'backup',
                  estimated_share: 1,
                },
              ],
            },
          ],
        },
      },
    })

    const testI18n = await createTestI18n('zhCN')
    renderSimulator(testI18n, {
      availableGroups: ['default', 'vip', 'auto'],
      initialModel: 'gpt-4o',
      initialGroup: 'auto',
    })

    fireEvent.change(screen.getByLabelText('Custom Auto Groups (optional)'), {
      target: { value: 'vip,default' },
    })
    fireEvent.change(screen.getByLabelText('Token Model Limits (optional)'), {
      target: { value: 'gpt-4o,claude-sonnet-4.6' },
    })
    fireEvent.click(screen.getByRole('button', { name: 'Run Simulation' }))

    await waitFor(() =>
      expect(
        document.querySelector('[data-slot="routing-simulation-result"]')
      ).toBeInTheDocument()
    )

    expect(getSpy).toHaveBeenCalledWith(
      '/api/channel/model-routing/simulate',
      expect.objectContaining({
        params: {
          model: 'gpt-4o',
          user_group: 'default',
          token_group: 'auto',
          token_auto_groups: 'vip,default',
          endpoint: '/v1/chat/completions',
          model_limits: 'gpt-4o,claude-sonnet-4.6',
        },
      })
    )

    const resultPanel = document.querySelector(
      '[data-slot="routing-simulation-result"]'
    )
    expect(resultPanel?.textContent).toContain('Allowed')
    expect(resultPanel?.textContent).toContain('Pricing configured')
    expect(resultPanel?.textContent).toContain('#101 openai-primary')
    expect(resultPanel?.textContent).toContain('→ openai/gpt-4o')
    expect(resultPanel?.textContent).toContain('Primary')
    expect(resultPanel?.textContent).toContain('Backup #2')
    expect(resultPanel?.textContent).toContain('1,200')
    expect(resultPanel?.textContent).toContain('K=1.25')
    expect(resultPanel?.textContent).toContain('75%')

    // Verify locale switch to zhTW keeps number formatting valid without throwing.
    await act(async () => {
      await testI18n.changeLanguage('zhTW')
    })
    expect(resultPanel?.textContent).toContain('1,200')
  })

  test('preserves 0x ratio for free groups and masks private names when sensitiveVisible is false', async () => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          allowed: true,
          strategy: 'weighted_random',
          user_group: 'default',
          token_group: 'secret-free',
          effective_group: 'secret-free',
          model: 'gpt-4o',
          endpoint: '/v1/chat/completions',
          pricing_ready: true,
          self_use_mode: false,
          usable_groups: ['default', 'secret-free'],
          resolved_groups: ['secret-free'],
          selected_group: 'secret-free',
          selected_group_ratio: 0,
          groups: [
            {
              group: 'secret-free',
              group_ratio: 0,
              chat_supported: true,
              eligible_count: 1,
              selected: true,
              channels: [
                {
                  id: 201,
                  name: 'internal-secret-channel',
                  tag: '',
                  type: 1,
                  status: 1,
                  priority: 100,
                  weight: 10,
                  weight_defaulted: false,
                  cost_multiplier: 0,
                  group: 'secret-free',
                  response_time: 100,
                  test_time: 0,
                  upstream_model: 'secret-provider/gpt-4o',
                  tier_rank: 1,
                  tier_role: 'primary',
                  estimated_share: 1,
                },
              ],
            },
          ],
        },
      },
    })

    const testI18n = await createTestI18n('en')
    renderSimulator(testI18n, {
      availableGroups: ['default', 'secret-free', 'secret-vip'],
      initialModel: 'gpt-4o',
      sensitiveVisible: false,
    })

    const user = userEvent.setup()
    await user.click(screen.getByLabelText('User Group'))
    const maskedOptions = await screen.findAllByRole('option')
    const optionTexts = maskedOptions.map((opt) => opt.textContent?.trim())
    expect(optionTexts).toEqual([
      'Public Plaza (default)',
      '•••• #1',
      '•••• #2',
    ])
    expect(optionTexts.join(' ')).not.toContain('secret-free')
    expect(optionTexts.join(' ')).not.toContain('secret-vip')
    await user.click(maskedOptions[2])

    const getSpy = vi.spyOn(api, 'get')
    fireEvent.click(screen.getByRole('button', { name: 'Run Simulation' }))

    await waitFor(() =>
      expect(
        document.querySelector('[data-slot="routing-simulation-result"]')
      ).toBeInTheDocument()
    )

    expect(getSpy).toHaveBeenCalledWith(
      '/api/channel/model-routing/simulate',
      expect.objectContaining({
        params: expect.objectContaining({
          user_group: 'secret-vip',
        }),
      })
    )

    const resultPanel = document.querySelector(
      '[data-slot="routing-simulation-result"]'
    )
    expect(resultPanel?.textContent).toContain('(0x)')
    expect(resultPanel?.textContent).toContain('#201 ••••')
    expect(resultPanel?.textContent).toContain('→ ••••')
    expect(resultPanel?.textContent).not.toContain('internal-secret-channel')
    expect(resultPanel?.textContent).not.toContain('secret-provider/gpt-4o')
    expect(resultPanel?.textContent).not.toContain('secret-free')
  })

  test('supports /v1/videos and custom endpoint paths and marks results stale when inputs change', async () => {
    const getSpy = vi
      .spyOn(api, 'get')
      .mockImplementation(async (_url, cfg) => {
        const params = (
          cfg as { params?: { model?: string; endpoint?: string } } | undefined
        )?.params
        return {
          data: {
            success: true,
            data: {
              allowed: true,
              strategy: 'weighted_random',
              user_group: 'default',
              token_group: '',
              effective_group: 'default',
              model: params?.model ?? 'sora-2',
              endpoint: params?.endpoint ?? '/v1/videos',
              pricing_ready: true,
              self_use_mode: false,
              usable_groups: ['default'],
              resolved_groups: ['default'],
              selected_group: 'default',
              selected_group_ratio: 1,
              groups: [],
            },
          },
        }
      })

    const testI18n = await createTestI18n('en')
    renderSimulator(testI18n, {
      availableGroups: ['default'],
      initialModel: 'sora-2',
    })

    const endpointInput = screen.getByLabelText<HTMLInputElement>('Endpoint')
    fireEvent.pointerDown(endpointInput)
    fireEvent.focus(endpointInput)

    const videosOption = await screen.findByRole('option', {
      name: '/v1/videos',
    })
    fireEvent.mouseDown(videosOption)
    expect(endpointInput.value).toBe('/v1/videos')

    fireEvent.click(screen.getByRole('button', { name: 'Run Simulation' }))
    await waitFor(() =>
      expect(
        document.querySelector('[data-slot="routing-simulation-result"]')
      ).toBeInTheDocument()
    )

    expect(getSpy).toHaveBeenLastCalledWith(
      '/api/channel/model-routing/simulate',
      expect.objectContaining({
        params: expect.objectContaining({
          model: 'sora-2',
          endpoint: '/v1/videos',
        }),
      })
    )

    const resultPanel = document.querySelector(
      '[data-slot="routing-simulation-result"]'
    )
    expect(resultPanel).not.toHaveAttribute('data-stale')
    expect(
      document.querySelector('[data-slot="routing-simulation-stale-badge"]')
    ).not.toBeInTheDocument()

    // Changing endpoint to a custom path marks the existing result stale.
    fireEvent.change(endpointInput, {
      target: { value: '/v1/custom/rerank' },
    })
    expect(resultPanel).toHaveAttribute('data-stale', 'true')
    expect(
      document.querySelector('[data-slot="routing-simulation-stale-badge"]')
        ?.textContent
    ).toContain('Parameters changed — run simulation to refresh')

    // Reverting to the simulated endpoint clears stale state immediately.
    fireEvent.change(endpointInput, {
      target: { value: '/v1/videos' },
    })
    expect(resultPanel).not.toHaveAttribute('data-stale')

    // Submitting a custom endpoint refreshes snapshot and clears stale indicator.
    fireEvent.change(endpointInput, {
      target: { value: '/v1/custom/rerank' },
    })
    expect(resultPanel).toHaveAttribute('data-stale', 'true')
    fireEvent.click(screen.getByRole('button', { name: 'Run Simulation' }))

    await waitFor(() => {
      expect(getSpy).toHaveBeenLastCalledWith(
        '/api/channel/model-routing/simulate',
        expect.objectContaining({
          params: expect.objectContaining({
            endpoint: '/v1/custom/rerank',
          }),
        })
      )
      expect(
        document.querySelector('[data-slot="routing-simulation-result"]')
      ).not.toHaveAttribute('data-stale')
    })
  })

  test('renders blocked alert details when simulation is blocked at auth or pricing stage', async () => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: {
        success: true,
        data: {
          allowed: false,
          blocked_stage: 'pricing',
          blocked_reason: 'model_price_not_configured',
          strategy: 'weighted_random',
          user_group: 'default',
          token_group: '',
          effective_group: 'default',
          model: 'unpriced-model',
          endpoint: '/v1/chat/completions',
          pricing_ready: false,
          self_use_mode: false,
          usable_groups: ['default'],
          resolved_groups: ['default'],
          selected_group: 'default',
          selected_group_ratio: 1,
          groups: [],
        },
      },
    })

    const testI18n = await createTestI18n('en')
    renderSimulator(testI18n, {
      availableGroups: ['default'],
    })

    fireEvent.change(screen.getByLabelText('Model'), {
      target: { value: 'unpriced-model' },
    })
    fireEvent.click(screen.getByRole('button', { name: 'Run Simulation' }))

    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain(
      'Model billing price is not configured (blocked outside self-use mode)'
    )
    expect(document.body.textContent).toContain('Blocked')
    expect(document.body.textContent).toContain('Pricing unset')
  })

  test('clears a previous successful result, re-enables button, and toasts when a subsequent simulation fails', async () => {
    const toastErrorSpy = vi
      .spyOn(toast, 'error')
      .mockImplementation(() => '' as unknown as string | number)
    const getSpy = vi
      .spyOn(api, 'get')
      .mockResolvedValueOnce({
        data: {
          success: true,
          data: {
            allowed: true,
            strategy: 'weighted_random',
            user_group: 'default',
            token_group: '',
            effective_group: 'default',
            model: 'gpt-4o',
            endpoint: '/v1/chat/completions',
            pricing_ready: true,
            self_use_mode: false,
            usable_groups: ['default'],
            resolved_groups: ['default'],
            selected_group: 'default',
            selected_group_ratio: 1,
            groups: [],
          },
        },
      })
      .mockResolvedValueOnce({
        data: {
          success: false,
          message: 'Failed to simulate routing. Please try again later',
        },
      })

    const testI18n = await createTestI18n('en')
    renderSimulator(testI18n, {
      availableGroups: ['default'],
      initialModel: 'gpt-4o',
    })

    const runButton = screen.getByRole('button', { name: 'Run Simulation' })
    fireEvent.click(runButton)

    await waitFor(() =>
      expect(
        document.querySelector('[data-slot="routing-simulation-result"]')
      ).toBeInTheDocument()
    )

    fireEvent.click(runButton)

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledTimes(2)
      expect(runButton).toBeEnabled()
      expect(
        document.querySelector('[data-slot="routing-simulation-result"]')
      ).not.toBeInTheDocument()
    })
    expect(toastErrorSpy).toHaveBeenCalled()
  })
})
