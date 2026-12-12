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
import { describe, expect, test } from 'vitest'

import { CHANNEL_STATUS } from '../../constants'
import type { Channel } from '../../types'
import {
  formatCostMultiplierLabel,
  getChannelCostMultiplier,
  getChannelGroupDisplayLabel,
  getChannelGroupFilterOptionLabel,
  getCostMultiplierVariant,
  groupChannelsBySupplier,
  parseChannelModelMapping,
} from '../channel-display'

const identityT = (key: string, options?: Record<string, unknown>) => {
  if (!options) return key
  return Object.entries(options).reduce(
    (acc, [k, v]) => acc.replaceAll(`{{${k}}}`, String(v)),
    key
  )
}

function makeChannel(overrides: Partial<Channel>): Channel {
  return {
    id: 1,
    type: 60,
    key: '',
    status: CHANNEL_STATUS.ENABLED,
    name: 'ch-1',
    created_time: 0,
    test_time: 0,
    response_time: 0,
    other: '',
    balance: 0,
    balance_updated_time: 0,
    models: 'gpt-5',
    group: 'default',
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
    ...overrides,
  }
}

describe('channel group friendly labels', () => {
  test('maps standard visibility groups while leaving custom groups untouched', () => {
    expect(getChannelGroupDisplayLabel('default', identityT)).toBe(
      'Public Plaza'
    )
    expect(getChannelGroupDisplayLabel('authorized', identityT)).toBe(
      'Authorized Only'
    )
    expect(getChannelGroupDisplayLabel('internal', identityT)).toBe(
      'Internal Only'
    )
    expect(getChannelGroupDisplayLabel('vip', identityT)).toBe('vip')
  })

  test('appends raw group key in filter dropdown labels for mapped groups', () => {
    expect(getChannelGroupFilterOptionLabel('default', identityT)).toBe(
      'Public Plaza (default)'
    )
    expect(getChannelGroupFilterOptionLabel('vip', identityT)).toBe('vip')
  })
})

describe('cost multiplier formatting and variants', () => {
  test('formats Chinese locales with 折 notation and non-Chinese locales with multiplier suffix', () => {
    expect(formatCostMultiplierLabel(0.33, 'zh-CN', identityT)).toBe('3.3折')
    expect(formatCostMultiplierLabel(0.5, 'zh-TW', identityT)).toBe('5折')
    expect(formatCostMultiplierLabel(0.33, 'en-US', identityT)).toBe('0.33x')
    expect(formatCostMultiplierLabel(0.78, 'ja-JP', identityT)).toBe('0.78x')
    expect(formatCostMultiplierLabel(1, 'zh-CN', identityT)).toBe('List Price')
    expect(formatCostMultiplierLabel(null, 'en-US', identityT)).toBe(
      'List Price'
    )
    expect(formatCostMultiplierLabel(1.25, 'zh-CN', identityT)).toBe('1.25x')
  })

  test('handles undefined locale without throwing and falls back to multiplier notation when zh discount rounds to 0 or 10', () => {
    expect(formatCostMultiplierLabel(0.33, undefined, identityT)).toBe('0.33x')
    expect(formatCostMultiplierLabel(1, undefined, identityT)).toBe(
      'List Price'
    )
    expect(formatCostMultiplierLabel(0.002, 'zh-CN', identityT)).toBe('0.002x')
    expect(formatCostMultiplierLabel(0.998, 'zh-CN', identityT)).toBe('0.998x')
    expect(formatCostMultiplierLabel(0.005, 'zh-CN', identityT)).toBe('0.1折')
    expect(formatCostMultiplierLabel(0.994, 'zh-CN', identityT)).toBe('9.9折')
    expect(formatCostMultiplierLabel(0.331, 'zh-CN', identityT)).toBe('3.3折')
    expect(formatCostMultiplierLabel(0.334, 'zh-CN', identityT)).toBe('3.3折')
  })

  test('assigns semantic variants by cost multiplier band', () => {
    expect(getCostMultiplierVariant(0.39)).toBe('success')
    expect(getCostMultiplierVariant(0.78)).toBe('info')
    expect(getCostMultiplierVariant(1)).toBe('neutral')
    expect(getCostMultiplierVariant(null)).toBe('neutral')
    expect(getCostMultiplierVariant(1.2)).toBe('warning')
  })

  test('parses valid cost_multiplier and rejects non-positive or invalid JSON', () => {
    expect(
      getChannelCostMultiplier(
        makeChannel({ setting: '{"cost_multiplier":0.42}' })
      )
    ).toBe(0.42)
    expect(
      getChannelCostMultiplier(
        makeChannel({ setting: '{"cost_multiplier":0}' })
      )
    ).toBeNull()
    expect(
      getChannelCostMultiplier(makeChannel({ setting: 'bad-json' }))
    ).toBeNull()
  })
})

describe('parseChannelModelMapping', () => {
  test('extracts string mappings and degrades safely on malformed JSON', () => {
    expect(
      parseChannelModelMapping(
        '{"claude-opus-4.8":"claude-opus-4-6-20260205","empty":""}'
      )
    ).toEqual({
      'claude-opus-4.8': 'claude-opus-4-6-20260205',
    })
    expect(parseChannelModelMapping('not-json')).toEqual({})
    expect(parseChannelModelMapping('')).toEqual({})
  })
})

describe('groupChannelsBySupplier', () => {
  test('aggregates models, cost range, status, and safe balance across supplier tiers and keeps untagged last', () => {
    const channels: Channel[] = [
      makeChannel({
        id: 1,
        name: '360商中-文本低价档',
        tag: '360商中',
        models: 'deepseek-v4-flash,qwen3.6-plus',
        group: 'default,authorized',
        setting: '{"cost_multiplier":0.33}',
        used_quota: 100000,
        balance: 50,
        balance_updated_time: 1700000000,
      }),
      makeChannel({
        id: 2,
        name: '360商中-文本高价档',
        tag: '360商中',
        status: CHANNEL_STATUS.AUTO_DISABLED,
        models: 'claude-opus-4.8,qwen3.6-plus',
        group: 'internal',
        setting: '{"cost_multiplier":0.78}',
        settings: '{"skip_balance_sync":true}',
        used_quota: 50000,
        balance: 50,
        balance_updated_time: 1700000000,
      }),
      makeChannel({
        id: 3,
        name: '手工渠道',
        tag: '',
        models: 'gpt-5.2',
        group: 'default',
      }),
    ]

    const groups = groupChannelsBySupplier(channels)
    expect(groups).toHaveLength(2)

    const supplier360 = groups[0]
    expect(supplier360.tag).toBe('360商中')
    expect(supplier360.isUntagged).toBe(false)
    expect(supplier360.enabledCount).toBe(1)
    expect(supplier360.autoDisabledCount).toBe(1)
    expect(supplier360.totalCount).toBe(2)
    expect(supplier360.minCost).toBe(0.33)
    expect(supplier360.maxCost).toBe(0.78)
    expect(supplier360.totalUsedQuota).toBe(150000)
    expect(supplier360.uniqueModels).toEqual([
      'claude-opus-4.8',
      'deepseek-v4-flash',
      'qwen3.6-plus',
    ])
    expect(supplier360.uniqueGroups).toEqual([
      'default',
      'authorized',
      'internal',
    ])
    // Secondary channel with skip_balance_sync=true must NOT double-count balance!
    expect(supplier360.balanceSummary.mode).toBe('single_currency')
    expect(supplier360.balanceSummary.currency).toBe('USD')
    expect(supplier360.balanceSummary.totalAmount).toBe(50)
    expect(supplier360.balanceSummary.accounts).toHaveLength(1)

    const untagged = groups[1]
    expect(untagged.isUntagged).toBe(true)
    expect(untagged.totalCount).toBe(1)
    expect(untagged.balanceSummary.mode).toBe('none')
  })

  test('switches balance summary to mixed mode when accounts report different currencies', () => {
    const channels: Channel[] = [
      makeChannel({
        id: 10,
        name: '鲸彩-Claude专线',
        tag: '鲸彩',
        balance: 100,
        balance_updated_time: 1700000000,
        balance_detail: { amount: 100, currency: 'USD' },
      }),
      makeChannel({
        id: 11,
        name: '鲸彩-DeepSeek专线',
        tag: '鲸彩',
        balance: 200,
        balance_updated_time: 1700000000,
        balance_detail: { amount: 200, currency: 'CNY' },
      }),
    ]

    const [jingcai] = groupChannelsBySupplier(channels)
    expect(jingcai.balanceSummary.mode).toBe('mixed')
    expect(jingcai.balanceSummary.accounts).toHaveLength(2)
  })
})
