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

import type { PlaygroundModelCapability } from '../../../types'
import { getInputControlState } from '../../input/input-control-utils'
import {
  getModelFallback,
  isModelChatUnsupported,
} from '../playground-option-utils'

describe('playground capability options', () => {
  const capabilities: PlaygroundModelCapability[] = [
    {
      model: 'MiniMax-Hailuo-2.3',
      operations: ['openai_video.create'],
      available: true,
    },
    {
      model: 'hybrid-video',
      operations: ['chat', 'openai_video.create'],
      available: true,
    },
    {
      model: 'gpt-4o',
      operations: ['chat'],
      available: true,
    },
    {
      model: 'unbound-model',
      operations: [],
      available: false,
      reason_code: 'no_supported_operation',
    },
    {
      model: 'folded-model',
      operations: ['openai_video.create'],
      available: true,
    },
    {
      model: 'Folded-Model',
      operations: ['chat'],
      available: true,
    },
  ]

  test('marks models with non-empty non-chat operations as unsupported and fails open otherwise', () => {
    expect(isModelChatUnsupported('MiniMax-Hailuo-2.3', capabilities)).toBe(
      true
    )
    expect(isModelChatUnsupported('minimax-hailuo-2.3', capabilities)).toBe(
      true
    )
    expect(isModelChatUnsupported('hybrid-video', capabilities)).toBe(false)
    expect(isModelChatUnsupported('gpt-4o', capabilities)).toBe(false)
    expect(isModelChatUnsupported('unbound-model', capabilities)).toBe(false)
    expect(isModelChatUnsupported('missing-model', capabilities)).toBe(false)
    expect(isModelChatUnsupported('MiniMax-Hailuo-2.3', [])).toBe(false)
    expect(isModelChatUnsupported('MiniMax-Hailuo-2.3', undefined)).toBe(false)
    expect(
      isModelChatUnsupported('malformed', [
        { model: 'malformed' } as unknown as PlaygroundModelCapability,
      ])
    ).toBe(false)
    expect(isModelChatUnsupported('FOLDED-MODEL', capabilities)).toBe(false)
    expect(isModelChatUnsupported('folded-model', capabilities)).toBe(false)
    expect(isModelChatUnsupported('Folded-Model', capabilities)).toBe(false)
    expect(
      isModelChatUnsupported('MiniMax-Hailuo-2.3', [
        {
          model: 'MiniMax-Hailuo-2.3',
          operations: ['openai_video.create'],
          available: true,
        },
        {
          model: 'minimax-hailuo-2.3',
          operations: ['chat'],
          available: true,
        },
      ])
    ).toBe(false)
  })

  test('prefers the first chat-capable model when falling back on group switch', () => {
    const models = [
      { label: 'MiniMax-Hailuo-2.3', value: 'MiniMax-Hailuo-2.3' },
      { label: 'gpt-4o', value: 'gpt-4o' },
    ]

    expect(getModelFallback(models, 'other-model', capabilities)).toBe('gpt-4o')
    expect(getModelFallback(models, 'MiniMax-Hailuo-2.3', capabilities)).toBe(
      null
    )
    expect(getModelFallback([models[0]], 'other-model', capabilities)).toBe(
      'MiniMax-Hailuo-2.3'
    )
  })

  test('disables submit when the selected model does not support chat', () => {
    const base = {
      groups: [{ label: 'default', value: 'default', ratio: 1 }],
      hasStopHandler: true,
      models: [{ label: 'MiniMax-Hailuo-2.3', value: 'MiniMax-Hailuo-2.3' }],
      text: 'hello',
    }

    expect(
      getInputControlState({ ...base, isChatUnsupported: true }).canSubmit
    ).toBe(false)
    expect(
      getInputControlState({ ...base, isChatUnsupported: false }).canSubmit
    ).toBe(true)
  })
})
