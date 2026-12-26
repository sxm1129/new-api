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
import { renderHook, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { beforeEach, describe, expect, test, vi } from 'vitest'

import { API_ENDPOINTS } from '../../constants'
import type { PlaygroundModelCapability } from '../../types'
import { usePlaygroundOptions } from '../use-playground-options'

const apiGet = vi.hoisted(() => vi.fn())

vi.mock('@/lib/api', () => ({
  api: {
    get: apiGet,
  },
}))

function createDeferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((promiseResolve) => {
    resolve = promiseResolve
  })
  return { promise, resolve }
}

function createWrapper() {
  const queryClient = new QueryClient({
    defaultOptions: {
      queries: {
        retry: false,
      },
    },
  })

  return function Wrapper(props: { children: ReactNode }) {
    return (
      <QueryClientProvider client={queryClient}>
        {props.children}
      </QueryClientProvider>
    )
  }
}

const DEFAULT_GROUPS_RESPONSE = {
  data: {
    success: true,
    data: {
      default: { desc: 'Default group', ratio: 1 },
    },
  },
}

const MIXED_MODEL_NAMES = ['MiniMax-Hailuo-2.3', 'gpt-4o']
const MIXED_MODEL_OPTIONS = [
  { label: 'MiniMax-Hailuo-2.3', value: 'MiniMax-Hailuo-2.3' },
  { label: 'gpt-4o', value: 'gpt-4o' },
]

const MIXED_CAPABILITIES: PlaygroundModelCapability[] = [
  {
    model: 'MiniMax-Hailuo-2.3',
    operations: ['openai_video.create'],
    available: true,
  },
  {
    model: 'gpt-4o',
    operations: ['chat'],
    available: true,
  },
]

describe('usePlaygroundOptions', () => {
  beforeEach(() => {
    apiGet.mockReset()
  })

  test('waits for capabilities before selecting fallback model when models resolve first', async () => {
    const capabilitiesDeferred = createDeferred<{
      data: {
        success: boolean
        data: { models: PlaygroundModelCapability[] }
      }
    }>()

    apiGet.mockImplementation((url: string) => {
      if (url === API_ENDPOINTS.USER_MODELS) {
        return Promise.resolve({
          data: { success: true, data: MIXED_MODEL_NAMES },
        })
      }
      if (url === API_ENDPOINTS.PLAYGROUND_CAPABILITIES) {
        return capabilitiesDeferred.promise
      }
      if (url === API_ENDPOINTS.USER_GROUPS) {
        return Promise.resolve(DEFAULT_GROUPS_RESPONSE)
      }
      return Promise.reject(new Error(`Unexpected GET ${url}`))
    })

    const setGroups = vi.fn()
    const setModels = vi.fn()
    const updateConfig = vi.fn()

    const { result } = renderHook(
      () =>
        usePlaygroundOptions({
          currentGroup: 'default',
          currentModel: 'old-model',
          setGroups,
          setModels,
          updateConfig,
        }),
      { wrapper: createWrapper() }
    )

    await waitFor(() => {
      expect(setModels).toHaveBeenCalledWith(MIXED_MODEL_OPTIONS)
    })
    expect(updateConfig).not.toHaveBeenCalled()

    capabilitiesDeferred.resolve({
      data: {
        success: true,
        data: { models: MIXED_CAPABILITIES },
      },
    })

    await waitFor(() => {
      expect(updateConfig).toHaveBeenCalledWith('model', 'gpt-4o')
    })
    expect(updateConfig).toHaveBeenCalledTimes(1)
    expect(setModels).toHaveBeenCalledTimes(1)
    expect(result.current.capabilities).toEqual(MIXED_CAPABILITIES)
  })

  test('falls back to the first model when capabilities return an empty list', async () => {
    apiGet.mockImplementation((url: string) => {
      if (url === API_ENDPOINTS.USER_MODELS) {
        return Promise.resolve({
          data: { success: true, data: MIXED_MODEL_NAMES },
        })
      }
      if (url === API_ENDPOINTS.PLAYGROUND_CAPABILITIES) {
        return Promise.resolve({
          data: { success: true, data: { models: [] } },
        })
      }
      if (url === API_ENDPOINTS.USER_GROUPS) {
        return Promise.resolve(DEFAULT_GROUPS_RESPONSE)
      }
      return Promise.reject(new Error(`Unexpected GET ${url}`))
    })

    const updateConfig = vi.fn()

    renderHook(
      () =>
        usePlaygroundOptions({
          currentGroup: 'default',
          currentModel: '',
          setGroups: vi.fn(),
          setModels: vi.fn(),
          updateConfig,
        }),
      { wrapper: createWrapper() }
    )

    await waitFor(() => {
      expect(updateConfig).toHaveBeenCalledWith('model', 'MiniMax-Hailuo-2.3')
    })
  })

  test('falls back to the first model when the capabilities request fails', async () => {
    apiGet.mockImplementation((url: string) => {
      if (url === API_ENDPOINTS.USER_MODELS) {
        return Promise.resolve({
          data: { success: true, data: MIXED_MODEL_NAMES },
        })
      }
      if (url === API_ENDPOINTS.PLAYGROUND_CAPABILITIES) {
        return Promise.reject(new Error('network unavailable'))
      }
      if (url === API_ENDPOINTS.USER_GROUPS) {
        return Promise.resolve(DEFAULT_GROUPS_RESPONSE)
      }
      return Promise.reject(new Error(`Unexpected GET ${url}`))
    })

    const updateConfig = vi.fn()

    renderHook(
      () =>
        usePlaygroundOptions({
          currentGroup: 'default',
          currentModel: '',
          setGroups: vi.fn(),
          setModels: vi.fn(),
          updateConfig,
        }),
      { wrapper: createWrapper() }
    )

    await waitFor(() => {
      expect(updateConfig).toHaveBeenCalledWith('model', 'MiniMax-Hailuo-2.3')
    })
  })

  test('clears currentModel only after capabilities settle when the group has no models', async () => {
    const capabilitiesDeferred = createDeferred<{
      data: {
        success: boolean
        data: { models: PlaygroundModelCapability[] }
      }
    }>()

    apiGet.mockImplementation((url: string) => {
      if (url === API_ENDPOINTS.USER_MODELS) {
        return Promise.resolve({
          data: { success: true, data: [] },
        })
      }
      if (url === API_ENDPOINTS.PLAYGROUND_CAPABILITIES) {
        return capabilitiesDeferred.promise
      }
      if (url === API_ENDPOINTS.USER_GROUPS) {
        return Promise.resolve({
          data: {
            success: true,
            data: {
              'empty-group': { desc: 'Empty group', ratio: 1 },
            },
          },
        })
      }
      return Promise.reject(new Error(`Unexpected GET ${url}`))
    })

    const setModels = vi.fn()
    const updateConfig = vi.fn()

    renderHook(
      () =>
        usePlaygroundOptions({
          currentGroup: 'empty-group',
          currentModel: 'gpt-4o',
          setGroups: vi.fn(),
          setModels,
          updateConfig,
        }),
      { wrapper: createWrapper() }
    )

    await waitFor(() => {
      expect(setModels).toHaveBeenCalledWith([])
    })
    expect(updateConfig).not.toHaveBeenCalled()

    capabilitiesDeferred.resolve({
      data: {
        success: true,
        data: { models: [] },
      },
    })

    await waitFor(() => {
      expect(updateConfig).toHaveBeenCalledWith('model', '')
    })
  })
})
