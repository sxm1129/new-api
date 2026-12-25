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

import { MODEL_FETCHABLE_TYPES } from '../../constants'
import { channelSchema } from '../../types'
import {
  buildSettingJSON,
  CHANNEL_FORM_DEFAULT_VALUES,
  channelFormSchema,
  COST_MULTIPLIER_MAX,
  COST_MULTIPLIER_MIN,
  parseCostMultiplierInput,
  transformChannelToFormDefaults,
  selectChannelUpdateFields,
  tagModelsForUpdate,
  transformFormDataToCreatePayload,
  transformFormDataToUpdatePayload,
  channelSaveUnpricedModels,
  type ChannelFieldBaseline,
  type ChannelFormValues,
} from '../channel-form'

function validChannelForm(
  overrides: Partial<ChannelFormValues> = {}
): ChannelFormValues {
  return {
    ...CHANNEL_FORM_DEFAULT_VALUES,
    name: 'Test Channel',
    type: 1,
    key: 'sk-test-key',
    models: 'gpt-4o',
    ...overrides,
  }
}

function makeChannel(overrides: Record<string, unknown> = {}) {
  return channelSchema.parse({
    id: 12,
    name: 'Existing Channel',
    type: 1,
    key: '',
    status: 1,
    created_time: 1,
    test_time: 0,
    response_time: 0,
    balance_updated_time: 0,
    models: 'gpt-4o',
    group: 'default',
    ...overrides,
  })
}

describe('channel setting preservation and cost_multiplier', () => {
  test('preserves cost_multiplier and unknown setting keys when editing and saving a channel', () => {
    const channel = makeChannel({
      setting: JSON.stringify({
        cost_multiplier: 0.75,
        future_flag: true,
        custom_nested: { region: 'cn-beijing', retries: 2 },
      }),
    })

    const defaults = transformChannelToFormDefaults(channel)
    const updatePayload = transformFormDataToUpdatePayload(defaults, channel.id)
    const savedSetting = JSON.parse(updatePayload.setting ?? '{}')

    expect(savedSetting).toMatchObject({
      cost_multiplier: 0.75,
      future_flag: true,
      custom_nested: { region: 'cn-beijing', retries: 2 },
    })
  })

  test('removes stale managed setting keys when reset to defaults while keeping unknown keys', () => {
    const channel = makeChannel({
      type: 1,
      setting: JSON.stringify({
        http_protocol: 'http1',
        http2_connection_shards: 4,
        tls_insecure_skip_verify: true,
        task_plugin_key: 'stale-plugin',
        future_flag: 'keep',
      }),
    })

    const defaults = transformChannelToFormDefaults(channel)
    const savedSetting = JSON.parse(
      buildSettingJSON({
        ...defaults,
        http_protocol: 'auto',
        http2_connection_shards: 1,
        tls_insecure_skip_verify: false,
      })
    )

    expect(savedSetting).toMatchObject({ future_flag: 'keep' })
    expect(savedSetting).not.toHaveProperty('http_protocol')
    expect(savedSetting).not.toHaveProperty('http2_connection_shards')
    expect(savedSetting).not.toHaveProperty('tls_insecure_skip_verify')
    expect(savedSetting).not.toHaveProperty('task_plugin_key')
  })

  test('rejects out-of-range, zero, negative, NaN, and infinite cost_multiplier values in schema validation', () => {
    for (const invalidValue of [
      0,
      0.0009,
      1e-308,
      10000.001,
      50000,
      -0.5,
      -10,
      Number.NaN,
      Number.POSITIVE_INFINITY,
      Number.NEGATIVE_INFINITY,
    ]) {
      const result = channelFormSchema.safeParse(
        validChannelForm({
          cost_multiplier: invalidValue,
        })
      )
      expect(result.success).toBe(false)
    }
  })

  test('accepts omitted or finite decimal cost_multiplier values within [0.001, 10000]', () => {
    expect(channelFormSchema.safeParse(validChannelForm()).success).toBe(true)
    for (const validValue of [
      COST_MULTIPLIER_MIN,
      0.85,
      1,
      COST_MULTIPLIER_MAX,
    ]) {
      expect(
        channelFormSchema.safeParse(
          validChannelForm({
            cost_multiplier: validValue,
          })
        ).success
      ).toBe(true)
    }
  })

  test('parses plain decimals and rejects hex, scientific notation, and signed strings for cost_multiplier', () => {
    expect(parseCostMultiplierInput('')).toBeUndefined()
    expect(parseCostMultiplierInput('   ')).toBeUndefined()
    expect(parseCostMultiplierInput('0.001')).toBe(0.001)
    expect(parseCostMultiplierInput(' 0.75 ')).toBe(0.75)
    expect(parseCostMultiplierInput('10000')).toBe(10000)

    for (const badInput of [
      '0x10',
      '1e-308',
      '1e2',
      '1E3',
      '-0.5',
      '+1.5',
      '.5',
      '1.',
      'Infinity',
      'abc',
    ]) {
      expect(Number.isNaN(parseCostMultiplierInput(badInput))).toBe(true)
    }
  })

  test('deletes cost_multiplier from setting JSON when cleared, non-positive, or out of bounds', () => {
    const baseSetting = JSON.stringify({
      cost_multiplier: 1.5,
      unknown_key: 'stay',
    })

    for (const clearedValue of [undefined, 0, 0.0001, 10001, -2, Number.NaN]) {
      const savedSetting = JSON.parse(
        buildSettingJSON(
          validChannelForm({
            setting: baseSetting,
            cost_multiplier: clearedValue,
          })
        )
      )
      expect(savedSetting).not.toHaveProperty('cost_multiplier')
      expect(savedSetting).toMatchObject({ unknown_key: 'stay' })
    }
  })

  test('ignores non-positive cost_multiplier from backend when loading form defaults', () => {
    const channel = makeChannel({
      setting: JSON.stringify({ cost_multiplier: 0 }),
    })

    const defaults = transformChannelToFormDefaults(channel)
    expect(defaults.cost_multiplier).toBeUndefined()
  })

  test('keeps an empty stored group empty instead of inventing default', () => {
    const channel = makeChannel({ group: '' })
    const defaults = transformChannelToFormDefaults(channel)
    expect(defaults.group).toEqual([])
  })
})

describe('skip_balance_sync channel other setting', () => {
  test('round-trips skip_balance_sync true through form defaults and update payload without dropping unknown settings keys', () => {
    const channel = makeChannel({
      settings: JSON.stringify({
        skip_balance_sync: true,
        custom_other_flag: 'preserve-me',
      }),
    })

    const defaults = transformChannelToFormDefaults(channel)
    expect(defaults.skip_balance_sync).toBe(true)

    const updatePayload = transformFormDataToUpdatePayload(defaults, channel.id)
    const savedSettings = JSON.parse(updatePayload.settings ?? '{}')
    expect(savedSettings).toMatchObject({
      skip_balance_sync: true,
      custom_other_flag: 'preserve-me',
    })
  })

  test('omits skip_balance_sync from settings JSON when disabled', () => {
    const createPayload = transformFormDataToCreatePayload(
      validChannelForm({
        settings: JSON.stringify({
          skip_balance_sync: true,
          custom_other_flag: 'preserve-me',
        }),
        skip_balance_sync: false,
      })
    )
    const savedSettings = JSON.parse(createPayload.channel.settings ?? '{}')
    expect(savedSettings).not.toHaveProperty('skip_balance_sync')
    expect(savedSettings).toMatchObject({ custom_other_flag: 'preserve-me' })
  })

  test('ignores non-object or malformed setting/settings JSON when building payloads', () => {
    const payload = transformFormDataToUpdatePayload(
      validChannelForm({
        setting: '[1, 2, 3]',
        settings: '["not-an-object"]',
        cost_multiplier: 1.25,
        skip_balance_sync: true,
      }),
      99
    )

    expect(JSON.parse(payload.setting ?? '{}')).toMatchObject({
      cost_multiplier: 1.25,
    })
    expect(JSON.parse(payload.settings ?? '{}')).toMatchObject({
      skip_balance_sync: true,
    })
  })
})

describe('tag model submission', () => {
  test('omits models that are unchanged or empty and submits a changed list', () => {
    expect(tagModelsForUpdate('gpt-4o,gpt-4o-mini', 'gpt-4o,gpt-4o-mini')).toBeUndefined()
    expect(tagModelsForUpdate('gpt-4o,gpt-4o-mini', '  ')).toBeUndefined()
    expect(tagModelsForUpdate('gpt-4o', 'gpt-4o,gpt-4o-mini')).toBe(
      'gpt-4o,gpt-4o-mini'
    )
  })
})

describe('channel snapshot fields', () => {
  const baseline: ChannelFieldBaseline = {
    models: 'gpt-4o',
    group: 'default',
    model_mapping: '',
    base_url: 'https://a.example',
    param_override: '',
    settings: '{}',
    setting: '',
    name: 'Test Channel',
    type: '1',
    auto_ban: '1',
    header_override: '',
    status_code_mapping: '',
    tag: '',
    remark: '',
    test_model: '',
    openai_organization: '',
    other: 'east',
  }

  test('omits an unchanged model list even when the latest record differs and sends a cleared other plus a diverged address', () => {
    const opened = validChannelForm({
      models: 'gpt-4o',
      other: 'east',
      base_url: 'https://a.example',
    })
    const latest = validChannelForm({
      models: 'gpt-4o-mini',
      other: 'east',
      base_url: 'https://a.example',
    })
    const current = validChannelForm({
      name: 'Renamed',
      models: 'gpt-4o',
      other: '',
      base_url: 'https://b.example',
    })
    const payload = selectChannelUpdateFields(
      transformFormDataToUpdatePayload(current, 7),
      opened,
      latest,
      baseline,
      7
    )
    expect(payload.name).toBe('Renamed')
    expect(payload).not.toHaveProperty('models')
    expect(payload).not.toHaveProperty('setting')
    expect(payload.other).toBe('')
    expect(payload.base_url).toBe('https://b.example')
    expect(payload.expected).toEqual({
      base_url: 'https://a.example',
      name: 'Test Channel',
      other: 'east',
    })
    expect(payload.priority).toBe(0)
  })
})

describe('channel other on update', () => {
  test('keeps an explicit empty other string so a cleared value can be saved', () => {
    const cleared = transformFormDataToUpdatePayload(
      validChannelForm({ other: '' }),
      7
    )
    expect(cleared.other).toBe('')
    const replaced = transformFormDataToUpdatePayload(
      validChannelForm({ other: 'west' }),
      7
    )
    expect(replaced.other).toBe('west')
  })
})

describe('manual routing edits', () => {
  test.each([
    ['priority', -1000],
    ['priority', 1000000],
    ['priority', 1.5],
    ['weight', -1],
    ['weight', 1000000],
    ['weight', 0.1],
  ] as const)('rejects %s = %s', (field, value) => {
    const result = channelFormSchema.safeParse(
      validChannelForm({ [field]: value })
    )
    expect(result.success).toBe(false)
    expect(result.error?.issues[0].path).toEqual([field])
  })
  test('distinguishes explicit zero from omitted fields when serializing', () => {
    const zero = validChannelForm({ weight: 0, priority: 0 })
    expect(transformFormDataToCreatePayload(zero).channel).toMatchObject({
      weight: 0,
      priority: 0,
    })
    const omitted = validChannelForm({ weight: undefined, priority: undefined })
    for (const payload of [
      transformFormDataToUpdatePayload(omitted, 42),
      transformFormDataToCreatePayload(omitted).channel,
    ]) {
      expect(payload).not.toHaveProperty('priority')
      expect(payload).not.toHaveProperty('weight')
    }
  })
})

test('Xinference and Sub2API channels require a Base URL', () => {
  for (const type of [47, 59]) {
    const blank = channelFormSchema.safeParse(
      validChannelForm({ type, base_url: '  ', models: 'local-model' })
    )
    expect(blank.success).toBe(false)
    expect(
      blank.success
        ? []
        : blank.error.issues.map((issue) => issue.path[0])
    ).toContain('base_url')
    expect(
      channelFormSchema.safeParse(
        validChannelForm({
          type,
          base_url: 'https://upstream.example',
          models: 'local-model',
        })
      ).success
    ).toBe(true)
  }
})

test('Midjourney channels require a proxy Base URL', () => {
  for (const type of [2, 5]) {
    const blank = channelFormSchema.safeParse(
      validChannelForm({ type, base_url: '  ', models: 'mj_imagine' })
    )
    expect(blank.success).toBe(false)
    expect(
      blank.success
        ? []
        : blank.error.issues.map((issue) => issue.path[0])
    ).toContain('base_url')
    expect(
      channelFormSchema.safeParse(
        validChannelForm({
          type,
          base_url: 'https://mj-proxy.example',
          models: 'mj_imagine',
        })
      ).success
    ).toBe(true)
  }
})

test('Azure, Jina, Cloudflare, VolcEngine, Baidu V2 and Submodel channels can fetch upstream models', () => {
  expect(MODEL_FETCHABLE_TYPES.has(3)).toBe(true)
  expect(MODEL_FETCHABLE_TYPES.has(7)).toBe(true)
  expect(MODEL_FETCHABLE_TYPES.has(8)).toBe(false)
  expect(MODEL_FETCHABLE_TYPES.has(27)).toBe(false)
  expect(MODEL_FETCHABLE_TYPES.has(38)).toBe(true)
  expect(MODEL_FETCHABLE_TYPES.has(39)).toBe(true)
  expect(MODEL_FETCHABLE_TYPES.has(45)).toBe(true)
  expect(MODEL_FETCHABLE_TYPES.has(46)).toBe(true)
  expect(MODEL_FETCHABLE_TYPES.has(53)).toBe(true)
})

test('channel save reports unpriced models from the API payload', () => {
  expect(channelSaveUnpricedModels({})).toEqual([])
  expect(
    channelSaveUnpricedModels({ unpriced_models: ['kling-v3', '  ', 'wan2.7-t2v'] })
  ).toEqual(['kling-v3', 'wan2.7-t2v'])
})
