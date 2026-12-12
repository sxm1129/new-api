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
import { formatNumber } from '@/lib/format'

import { CHANNEL_STATUS } from '../constants'
import type { Channel } from '../types'
import {
  parseChannelOtherSettings,
  parseChannelSettings,
  parseGroupsList,
  parseModelsList,
} from './channel-utils'

type TranslateFn = (key: string, options?: Record<string, unknown>) => string

const FRIENDLY_GROUP_LABEL_KEYS: Record<string, string> = {
  default: 'Public Plaza',
  authorized: 'Authorized Only',
  internal: 'Internal Only',
}

export function hasFriendlyChannelGroupLabel(group: string): boolean {
  return Object.hasOwn(FRIENDLY_GROUP_LABEL_KEYS, group.trim())
}

export function getChannelGroupDisplayLabel(
  group: string,
  t: TranslateFn
): string {
  const key = group.trim()
  const labelKey = FRIENDLY_GROUP_LABEL_KEYS[key]
  return labelKey ? t(labelKey) : key
}

export function getChannelGroupFilterOptionLabel(
  group: string,
  t: TranslateFn
): string {
  const key = group.trim()
  const friendly = FRIENDLY_GROUP_LABEL_KEYS[key]
  if (!friendly) {
    return key
  }
  return `${t(friendly)} (${key})`
}

export function getChannelCostMultiplier(
  channel: Pick<Channel, 'setting'>
): number | null {
  const parsed = parseChannelSettings(channel.setting)
  const raw = parsed.cost_multiplier
  if (typeof raw !== 'number' || !Number.isFinite(raw) || raw <= 0) {
    return null
  }
  return raw
}

export function getEffectiveCostMultiplier(
  multiplier: number | null | undefined
): number {
  if (
    typeof multiplier !== 'number' ||
    !Number.isFinite(multiplier) ||
    multiplier <= 0
  ) {
    return 1
  }
  return multiplier
}

export function getCostMultiplierVariant(
  multiplier: number | null | undefined
): 'success' | 'info' | 'neutral' | 'warning' {
  if (
    typeof multiplier !== 'number' ||
    !Number.isFinite(multiplier) ||
    multiplier <= 0 ||
    Math.abs(multiplier - 1) < 1e-6
  ) {
    return 'neutral'
  }
  if (multiplier <= 0.5) {
    return 'success'
  }
  if (multiplier < 1) {
    return 'info'
  }
  return 'warning'
}

export function formatCostMultiplierLabel(
  multiplier: number | null | undefined,
  locale: string | undefined,
  t: TranslateFn
): string {
  if (
    typeof multiplier !== 'number' ||
    !Number.isFinite(multiplier) ||
    multiplier <= 0 ||
    Math.abs(multiplier - 1) < 1e-6
  ) {
    return t('List Price')
  }
  if (multiplier < 1 && locale?.toLowerCase().startsWith('zh')) {
    const discount = Math.round(multiplier * 100) / 10
    if (discount > 0 && discount < 10) {
      const formatted = formatNumber(discount, locale)
      return t('{{value}}折', { value: formatted })
    }
  }
  const formatted = Intl.NumberFormat(locale, {
    maximumFractionDigits: 3,
  }).format(multiplier)
  return `${formatted}x`
}

export function parseChannelModelMapping(
  raw: string | null | undefined
): Record<string, string> {
  if (!raw || !raw.trim() || raw.trim() === '{}') {
    return {}
  }
  try {
    const parsed = JSON.parse(raw) as unknown
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      return {}
    }
    const result: Record<string, string> = {}
    for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
      if (typeof v === 'string' && v.trim()) {
        result[k.trim()] = v.trim()
      }
    }
    return result
  } catch {
    return {}
  }
}

export interface SupplierBalanceAccount {
  channelId: number
  channelName: string
  amount: number
  currency: string
  unlimited: boolean
}

export interface SupplierBalanceSummary {
  mode: 'none' | 'single_currency' | 'mixed'
  currency?: string
  totalAmount?: number
  hasUnlimited: boolean
  accounts: SupplierBalanceAccount[]
}

export interface SupplierGroupSummary {
  tag: string
  isUntagged: boolean
  channels: Channel[]
  enabledCount: number
  autoDisabledCount: number
  disabledCount: number
  totalCount: number
  uniqueModels: string[]
  uniqueGroups: string[]
  minCost: number | null
  maxCost: number | null
  totalUsedQuota: number
  balanceSummary: SupplierBalanceSummary
}

export function summarizeSupplierGroup(
  tag: string,
  channels: Channel[]
): SupplierGroupSummary {
  const trimmedTag = tag.trim()
  let enabledCount = 0
  let autoDisabledCount = 0
  let totalUsedQuota = 0
  let minCost = Number.POSITIVE_INFINITY
  let maxCost = 0
  let hasAnyCost = false

  const modelSet = new Set<string>()
  const groupSet = new Set<string>()
  const balanceAccounts: SupplierBalanceAccount[] = []

  for (const ch of channels) {
    if (ch.status === CHANNEL_STATUS.ENABLED) {
      enabledCount++
    } else if (ch.status === CHANNEL_STATUS.AUTO_DISABLED) {
      autoDisabledCount++
    }
    totalUsedQuota += ch.used_quota || 0

    for (const m of parseModelsList(ch.models)) {
      modelSet.add(m)
    }
    for (const g of parseGroupsList(ch.group)) {
      groupSet.add(g)
    }

    const effCost = getEffectiveCostMultiplier(getChannelCostMultiplier(ch))
    hasAnyCost = true
    if (effCost < minCost) minCost = effCost
    if (effCost > maxCost) maxCost = effCost

    const otherSettings = parseChannelOtherSettings(ch.settings)
    if (!otherSettings.skip_balance_sync && ch.balance_updated_time > 0) {
      const detail = ch.balance_detail
      const currency = detail?.currency?.trim().toUpperCase() || 'USD'
      const unlimited = Boolean(detail?.unlimited)
      const amount =
        detail?.amount != null && Number.isFinite(detail.amount)
          ? detail.amount
          : ch.balance || 0
      balanceAccounts.push({
        channelId: ch.id,
        channelName: ch.name,
        amount,
        currency,
        unlimited,
      })
    }
  }

  const uniqueModels = [...modelSet].sort((a, b) =>
    a.toLowerCase().localeCompare(b.toLowerCase())
  )
  const uniqueGroups = [...groupSet].sort((a, b) => {
    if (a === 'default') return -1
    if (b === 'default') return 1
    return a.localeCompare(b)
  })

  const balanceSummary = buildSupplierBalanceSummary(balanceAccounts)

  return {
    tag: trimmedTag,
    isUntagged: trimmedTag === '',
    channels,
    enabledCount,
    autoDisabledCount,
    disabledCount: channels.length - enabledCount,
    totalCount: channels.length,
    uniqueModels,
    uniqueGroups,
    minCost: hasAnyCost ? minCost : null,
    maxCost: hasAnyCost ? maxCost : null,
    totalUsedQuota,
    balanceSummary,
  }
}

function buildSupplierBalanceSummary(
  accounts: SupplierBalanceAccount[]
): SupplierBalanceSummary {
  if (accounts.length === 0) {
    return { mode: 'none', hasUnlimited: false, accounts: [] }
  }
  const hasUnlimited = accounts.some((acc) => acc.unlimited)
  const currencies = new Set(accounts.map((acc) => acc.currency))
  if (currencies.size === 1 && !hasUnlimited && accounts.length === 1) {
    return {
      mode: 'single_currency',
      currency: accounts[0].currency,
      totalAmount: accounts[0].amount,
      hasUnlimited: false,
      accounts,
    }
  }
  if (currencies.size === 1 && !hasUnlimited) {
    const currency = accounts[0].currency
    const totalAmount = accounts.reduce((sum, acc) => sum + acc.amount, 0)
    return {
      mode: 'single_currency',
      currency,
      totalAmount,
      hasUnlimited: false,
      accounts,
    }
  }
  return {
    mode: 'mixed',
    hasUnlimited,
    accounts,
  }
}

export function groupChannelsBySupplier(
  channels: Channel[]
): SupplierGroupSummary[] {
  const grouped = new Map<string, Channel[]>()
  const order: string[] = []
  let hasUntagged = false

  for (const ch of channels) {
    const tag = (ch.tag ?? '').trim()
    if (tag === '') {
      hasUntagged = true
      const list = grouped.get('')
      if (list) {
        list.push(ch)
      } else {
        grouped.set('', [ch])
      }
      continue
    }
    const existing = grouped.get(tag)
    if (existing) {
      existing.push(ch)
    } else {
      grouped.set(tag, [ch])
      order.push(tag)
    }
  }

  const summaries = order.map((tag) =>
    summarizeSupplierGroup(tag, grouped.get(tag) ?? [])
  )
  if (hasUntagged) {
    summaries.push(summarizeSupplierGroup('', grouped.get('') ?? []))
  }
  return summaries
}
