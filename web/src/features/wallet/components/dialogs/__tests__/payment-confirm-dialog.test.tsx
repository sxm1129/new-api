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
import { act, render, screen } from '@testing-library/react'
import { createInstance } from 'i18next'
import { I18nextProvider, initReactI18next } from 'react-i18next'
import { afterEach, describe, expect, test, vi } from 'vitest'

import {
  DEFAULT_CURRENCY_CONFIG,
  useSystemConfigStore,
  type CurrencyConfig,
} from '@/stores/system-config-store'

import { PaymentConfirmDialog } from '../payment-confirm-dialog'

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

function setCurrencyConfig(overrides: Partial<CurrencyConfig>) {
  useSystemConfigStore.getState().setConfig({
    currency: {
      ...DEFAULT_CURRENCY_CONFIG,
      ...overrides,
    },
  })
}

function getTopupAmountValue(): string {
  const label = screen.getByText('Topup Amount')
  const valueNode = label.parentElement?.querySelector('span:last-child')
  if (!valueNode) {
    throw new Error('Expected Topup Amount value element')
  }
  return valueNode.textContent?.trim() ?? ''
}

afterEach(() => {
  setCurrencyConfig(DEFAULT_CURRENCY_CONFIG)
  localStorage.clear()
  vi.restoreAllMocks()
})

describe('PaymentConfirmDialog currency modes', () => {
  test('formats USD topup amount without multiplying by configured usdExchangeRate', async () => {
    setCurrencyConfig({
      quotaDisplayType: 'USD',
      usdExchangeRate: 7.3,
    })
    const testI18n = await createTestI18n('en')

    render(
      <I18nextProvider i18n={testI18n}>
        <PaymentConfirmDialog
          open
          onOpenChange={() => undefined}
          onConfirm={() => undefined}
          topupAmount={10}
          paymentAmount={10}
          paymentMethod={{ type: 'stripe', name: 'Stripe' }}
          calculating={false}
          processing={false}
          usdExchangeRate={1}
        />
      </I18nextProvider>
    )

    expect(getTopupAmountValue()).toBe('$10')
  })

  test('converts USD topup amount using usdExchangeRate in CNY mode and shows discount savings', async () => {
    setCurrencyConfig({
      quotaDisplayType: 'CNY',
      usdExchangeRate: 7.3,
    })
    const testI18n = await createTestI18n('zhCN')

    render(
      <I18nextProvider i18n={testI18n}>
        <PaymentConfirmDialog
          open
          onOpenChange={() => undefined}
          onConfirm={() => undefined}
          topupAmount={10}
          paymentAmount={40}
          paymentMethod={{ type: 'alipay', name: 'Alipay' }}
          calculating={false}
          processing={false}
          discountRate={0.8}
          usdExchangeRate={7.3}
        />
      </I18nextProvider>
    )

    expect(getTopupAmountValue()).toBe('¥73')
    expect(screen.getByText('40')).toBeInTheDocument()
    expect(screen.getByText('50')).toBeInTheDocument()
    expect(screen.getByText('10')).toBeInTheDocument()

    await act(async () => {
      await testI18n.changeLanguage('zhTW')
    })
    expect(getTopupAmountValue()).toBe('¥73')
  })

  test('renders raw token quota in TOKENS mode without $36.5M usdExchangeRate inflation', async () => {
    setCurrencyConfig({
      quotaDisplayType: 'TOKENS',
      quotaPerUnit: 500_000,
      usdExchangeRate: 7.3,
    })
    const testI18n = await createTestI18n('en')

    render(
      <I18nextProvider i18n={testI18n}>
        <PaymentConfirmDialog
          open
          onOpenChange={() => undefined}
          onConfirm={() => undefined}
          topupAmount={5_000_000}
          paymentAmount={73}
          paymentMethod={{ type: 'stripe', name: 'Stripe' }}
          calculating={false}
          processing={false}
          usdExchangeRate={7.3}
        />
      </I18nextProvider>
    )

    const topupDisplay = getTopupAmountValue()
    expect(topupDisplay).toBe('5000000')
    expect(topupDisplay).not.toContain('$')
    expect(topupDisplay).not.toContain('36,500,000')
    expect(topupDisplay).not.toContain('36500000')
  })

  test('formats CUSTOM currency using customCurrencySymbol and customCurrencyExchangeRate', async () => {
    setCurrencyConfig({
      quotaDisplayType: 'CUSTOM',
      customCurrencySymbol: '€',
      customCurrencyExchangeRate: 0.92,
      usdExchangeRate: 7.3,
    })
    const testI18n = await createTestI18n('en')

    render(
      <I18nextProvider i18n={testI18n}>
        <PaymentConfirmDialog
          open
          onOpenChange={() => undefined}
          onConfirm={() => undefined}
          topupAmount={10}
          paymentAmount={9.2}
          paymentMethod={{ type: 'stripe', name: 'Stripe' }}
          calculating={false}
          processing={false}
          usdExchangeRate={7.3}
        />
      </I18nextProvider>
    )

    expect(getTopupAmountValue()).toBe('€ 9.2')
  })
})
