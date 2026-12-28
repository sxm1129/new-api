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
import { afterEach, beforeEach, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import { SubscriptionPlansCard } from '../components/subscription-plans-card'
import type { TopupInfo } from '../types'

const samplePlan = {
  plan: {
    id: 1,
    title: 'Pro Monthly',
    subtitle: 'For daily workflows',
    price_amount: 19,
    currency: 'USD',
    duration_unit: 'month',
    duration_value: 1,
    total_amount: 5_000_000,
    reset_period: 'none',
    upgrade_group: '',
    max_purchase_per_user: 0,
    allow_balance_pay: true,
    stripe_price_id: 'price_pro',
    creem_product_id: 'prod_creem',
    waffo_pancake_product_id: 'prod_pancake',
  },
}

beforeEach(() => {
  vi.spyOn(api, 'get').mockImplementation(async (url) => {
    if (url === '/api/subscription/plans') {
      return { data: { success: true, data: [samplePlan] } }
    }
    if (url === '/api/subscription/self') {
      return {
        data: {
          success: true,
          data: {
            billing_preference: 'subscription_first',
            subscriptions: [],
            all_subscriptions: [],
          },
        },
      }
    }
    throw new Error(`Unexpected GET ${url}`)
  })
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

test('excludes waffo_pancake, waffo, stripe, and creem from the subscription Epay method dropdown', async () => {
  const user = userEvent.setup()
  const topupInfo: TopupInfo = {
    enable_online_topup: true,
    enable_stripe_topup: true,
    enable_creem_topup: true,
    enable_waffo_pancake_topup: true,
    pay_methods: [
      { type: 'alipay', name: 'Alipay' },
      { type: 'wxpay', name: 'WeChat Pay' },
      { type: 'stripe', name: 'Stripe' },
      { type: 'creem', name: 'Creem' },
      { type: 'waffo', name: 'Waffo' },
      { type: 'waffo_pancake', name: 'Pancake' },
    ],
    min_topup: 1,
    stripe_min_topup: 1,
    amount_options: [],
    discount: {},
  }

  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  render(
    <QueryClientProvider client={queryClient}>
      <SubscriptionPlansCard topupInfo={topupInfo} userQuota={10_000_000} />
    </QueryClientProvider>
  )

  await user.click(await screen.findByRole('button', { name: 'Subscribe Now' }))
  const dialog = await screen.findByRole('dialog')

  // Dedicated Waffo Pancake checkout button is still shown.
  expect(
    within(dialog).getByRole('button', { name: 'Waffo Pancake' })
  ).toBeVisible()

  // Open the Epay combobox dropdown and verify only true Epay methods appear.
  const epayCombobox = within(dialog).getByRole('combobox')
  await user.click(epayCombobox)
  const listbox = await screen.findByRole('listbox')
  const optionLabels = within(listbox)
    .getAllByRole('option')
    .map((option) => option.textContent)

  expect(optionLabels).toEqual(['Alipay', 'WeChat Pay'])
  expect(optionLabels).not.toContain('Pancake')
  expect(optionLabels).not.toContain('Waffo')
  expect(optionLabels).not.toContain('Stripe')
  expect(optionLabels).not.toContain('Creem')
})

test('omits the Epay selector when pay_methods only contains non-Epay providers such as waffo_pancake', async () => {
  const user = userEvent.setup()
  const topupInfo: TopupInfo = {
    enable_online_topup: true,
    enable_waffo_pancake_topup: true,
    pay_methods: [
      { type: 'waffo_pancake', name: 'Pancake' },
      { type: 'waffo', name: 'Waffo' },
      { type: 'stripe', name: 'Stripe' },
    ],
    min_topup: 1,
    stripe_min_topup: 1,
    amount_options: [],
    discount: {},
  }

  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  render(
    <QueryClientProvider client={queryClient}>
      <SubscriptionPlansCard topupInfo={topupInfo} userQuota={10_000_000} />
    </QueryClientProvider>
  )

  await user.click(await screen.findByRole('button', { name: 'Subscribe Now' }))
  const dialog = await screen.findByRole('dialog')

  expect(within(dialog).queryByRole('combobox')).not.toBeInTheDocument()
  expect(
    within(dialog).getByRole('button', { name: 'Waffo Pancake' })
  ).toBeVisible()
})
