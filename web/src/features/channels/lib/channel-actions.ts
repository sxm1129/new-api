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
import { queryOptions, type QueryClient } from '@tanstack/react-query'
import i18next from 'i18next'
import { toast } from 'sonner'

import { hasPermission } from '@/lib/admin-permissions'
import { handleServerError } from '@/lib/handle-server-error'
import {
  getServerMessage,
  getServerErrorStatus,
  requireServerSuccess,
} from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import {
  getGroups,
  getAllModels,
  getChannelTypeModels,
  getTagModels,
  copyChannel,
  deleteChannel,
  testChannel,
  updateChannel,
  updateChannelStatus,
  batchUpdateChannelStatus,
  batchDeleteChannels,
  batchSetChannelTag,
  enableTagChannels,
  disableTagChannels,
  deleteDisabledChannels,
  fixChannelAbilities,
  editTagChannels,
  testAllChannels,
  updateAllChannelsBalance,
  getChannelBalanceTask,
  type ChannelBalanceTask,
} from '../api'
import { CHANNEL_STATUS, ERROR_MESSAGES, SUCCESS_MESSAGES } from '../constants'
import type {
  Channel,
  ChannelTestResponse,
  CopyChannelParams,
  GetChannelResponse,
  SearchChannelsResponse,
} from '../types'
import {
  channelFieldWriteGuard,
  discardChannelFieldWrites,
} from './channel-field-update'

// ============================================================================
// Query Keys
// ============================================================================

// ChannelRead failures clear the whole view. Other failures have an inline retry.
export const channelSnapshotMeta = {
  channelRead: true,
  redirectOnServerError: false,
  errorToast: false,
} as const

export const channelsQueryKeys = {
  all: ['channels'] as const,
  defaultBaseURLs: () =>
    [...channelsQueryKeys.all, 'default_base_urls'] as const,
  lists: () => [...channelsQueryKeys.all, 'list'] as const,
  list: (params: Record<string, unknown>) =>
    [...channelsQueryKeys.lists(), params] as const,
  modelRoutings: () => [...channelsQueryKeys.all, 'model-routing'] as const,
  modelRouting: (params: Record<string, unknown>) =>
    [...channelsQueryKeys.modelRoutings(), params] as const,
  details: () => [...channelsQueryKeys.all, 'detail'] as const,
  detail: (id: number) => [...channelsQueryKeys.details(), id] as const,
  pluginCredentials: (id: number) =>
    [...channelsQueryKeys.detail(id), 'plugin_credentials'] as const,
  volcAsset: (id: number) =>
    [...channelsQueryKeys.detail(id), 'volc_asset'] as const,
}

// All observers, including closed dialogs, must share the same error policy.
export const channelGroupOptions = queryOptions({
  queryKey: ['groups', 'channels'],
  queryFn: async () => requireServerSuccess(await getGroups()),
  meta: { redirectOnServerError: false },
})

export const channelModelOptions = queryOptions({
  queryKey: [...channelsQueryKeys.all, 'models'],
  queryFn: async () => requireServerSuccess(await getAllModels()),
  meta: channelSnapshotMeta,
})

export function channelTypeModelOptions(channelType: number) {
  return queryOptions({
    queryKey: [...channelsQueryKeys.all, 'models', channelType],
    queryFn: async () =>
      requireServerSuccess(await getChannelTypeModels(channelType)),
    meta: channelSnapshotMeta,
  })
}

export function channelTagModelOptions(tag: string) {
  return queryOptions({
    queryKey: [...channelsQueryKeys.all, 'tag-models', tag],
    queryFn: async () => requireServerSuccess(await getTagModels(tag)),
    meta: channelSnapshotMeta,
  })
}

// Keep the guard while a channel query can finish or be reused, even if the
// user has navigated away. Only the UI callbacks belong to a mounted page.
const channelObservers = new WeakMap<
  QueryClient,
  ReturnType<typeof watchChannelAccess>
>()

function watchChannelAccess(client: QueryClient) {
  const callbacks = new Set<() => void>()
  const cache = client.getQueryCache()
  const releaseIfIdle = () => {
    if (
      callbacks.size ||
      cache
        .getAll()
        .some(
          ({ queryKey }) =>
            queryKey[0] === 'channels' || queryKey[0] === 'channel-ops'
        )
    ) {
      return
    }
    stopAuth()
    stopCache()
    channelObservers.delete(client)
  }
  const stopAuth = useAuthStore.subscribe(({ auth }, previous) => {
    if (
      hasPermission(previous.auth.user, 'channel', 'read') &&
      !hasPermission(auth.user, 'channel', 'read')
    ) {
      discardChannelFieldWrites(client)
      for (const close of callbacks) close()
      client.removeQueries({ queryKey: channelsQueryKeys.all })
      client.removeQueries({ queryKey: ['channel-ops'] })
    }
  })
  const stopCache = cache.subscribe((event) => {
    if (event.type === 'removed') {
      releaseIfIdle()
      return
    }
    if (
      event.type !== 'updated' ||
      event.action.type !== 'error' ||
      !event.query.meta?.channelRead
    ) {
      return
    }
    const status = getServerErrorStatus(event.action.error)
    if (status !== 401 && status !== 403) return

    discardChannelFieldWrites(client)
    for (const close of callbacks) close()
    // Cancel before clearing so that late responses cannot restore rows.
    void client.cancelQueries({ queryKey: channelsQueryKeys.all })
    void client.cancelQueries({ queryKey: ['channel-ops'] })
    client.setQueriesData({ queryKey: channelsQueryKeys.lists() }, null)
    client.setQueriesData({ queryKey: channelsQueryKeys.modelRoutings() }, null)
    client.setQueriesData({ queryKey: ['channel-ops'] }, null)
    client.removeQueries({
      queryKey: channelsQueryKeys.all,
      predicate: ({ queryKey }) =>
        queryKey[1] !== 'list' && queryKey[1] !== 'model-routing',
    })
  })
  return { callbacks, releaseIfIdle }
}

export function observeChannelAccess(
  client: QueryClient,
  onDenied: () => void
) {
  const observer = channelObservers.get(client) ?? watchChannelAccess(client)
  channelObservers.set(client, observer)
  observer.callbacks.add(onDenied)
  return () => {
    observer.callbacks.delete(onDenied)
    observer.releaseIfIdle()
  }
}

export function patchChannelListItem(
  client: QueryClient,
  id: number,
  patch: Partial<
    Pick<Channel, 'weight' | 'priority' | 'response_time' | 'test_time'>
  >
) {
  client.setQueriesData<SearchChannelsResponse>(
    {
      queryKey: channelsQueryKeys.lists(),
      // A cache write clears the query error and would unlock stale rows.
      predicate: (query) => query.state.status === 'success',
    },
    (cached) => {
      const data = cached?.data
      if (!cached || !data?.items?.length) return undefined
      const index = data.items.findIndex((item) => item.id === id)
      if (index === -1) return undefined
      const items = [...data.items]
      items[index] = { ...items[index], ...patch }
      return { ...cached, data: { ...data, items } }
    }
  )
}

/**
 * Invalidate both channel list and model-routing queries after channel mutations.
 */
export function invalidateChannelQueries(
  queryClient?: QueryClient,
  saved?: { id: number; field: 'weight' | 'priority'; value: number }
): Promise<void> {
  if (!queryClient) {
    return Promise.resolve()
  }
  // A remounted view may still be making its first read. Invalidation
  // alone lets that in-flight request become the post-save snapshot.
  void queryClient.cancelQueries({ queryKey: channelsQueryKeys.lists() })
  void queryClient.cancelQueries({
    queryKey: channelsQueryKeys.modelRoutings(),
  })
  void queryClient.cancelQueries({ queryKey: channelsQueryKeys.details() })
  // A remounted editor needs the acknowledged value while the next GET runs.
  if (saved) {
    patchChannelListItem(queryClient, saved.id, { [saved.field]: saved.value })
  }
  return Promise.all([
    queryClient.invalidateQueries({ queryKey: channelsQueryKeys.lists() }),
    queryClient.invalidateQueries({
      queryKey: channelsQueryKeys.modelRoutings(),
    }),
    queryClient.invalidateQueries({ queryKey: channelsQueryKeys.details() }),
  ]).then(() => undefined)
}

function getChannelTestResponseTime(
  response: ChannelTestResponse
): number | undefined {
  const responseTime = response.data?.response_time
  if (typeof responseTime === 'number' && Number.isFinite(responseTime)) {
    return responseTime
  }

  if (
    typeof response.time === 'number' &&
    Number.isFinite(response.time) &&
    response.time > 0
  ) {
    return Math.round(response.time * 1000)
  }

  return undefined
}

function formatChannelTestDuration(responseTime?: number): string | undefined {
  if (responseTime === undefined) return undefined

  if (responseTime >= 1000) {
    return `${(responseTime / 1000).toFixed(2)} s`
  }

  return `${Math.max(1, Math.round(responseTime))} ms`
}

function getChannelTestLabel(options?: {
  channelName?: string
  testModel?: string
}): string {
  const channelName = options?.channelName?.trim()
  const testModel = options?.testModel?.trim()

  if (channelName && testModel) {
    return i18next.t('Channel {{name}} model {{model}}', {
      name: channelName,
      model: testModel,
    })
  }

  if (channelName) {
    return i18next.t('Channel {{name}}', { name: channelName })
  }

  if (testModel) {
    return i18next.t('Model {{model}}', { model: testModel })
  }

  return i18next.t('Channel')
}

// ============================================================================
// Single Channel Actions
// ============================================================================

/**
 * Enable a channel
 */
export async function handleEnableChannel(
  id: number,
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  try {
    const response = await updateChannelStatus(id, CHANNEL_STATUS.ENABLED)
    if (response.success) {
      toast.success(i18next.t(SUCCESS_MESSAGES.ENABLED))
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    } else {
      handleServerError(response, i18next.t(ERROR_MESSAGES.UPDATE_FAILED))
    }
  } catch (error) {
    handleServerError(error, i18next.t(ERROR_MESSAGES.UPDATE_FAILED))
  }
}

/**
 * Disable a channel
 */
export async function handleDisableChannel(
  id: number,
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  try {
    const response = await updateChannelStatus(
      id,
      CHANNEL_STATUS.MANUAL_DISABLED
    )
    if (response.success) {
      toast.success(i18next.t(SUCCESS_MESSAGES.DISABLED))
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    } else {
      handleServerError(response, i18next.t(ERROR_MESSAGES.UPDATE_FAILED))
    }
  } catch (error) {
    handleServerError(error, i18next.t(ERROR_MESSAGES.UPDATE_FAILED))
  }
}

/**
 * Toggle channel status (enable/disable)
 */
export async function handleToggleChannelStatus(
  id: number,
  currentStatus: number,
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  if (currentStatus === CHANNEL_STATUS.ENABLED) {
    await handleDisableChannel(id, queryClient, onSuccess)
  } else {
    await handleEnableChannel(id, queryClient, onSuccess)
  }
}

/**
 * Delete a channel
 */
export async function handleDeleteChannel(
  id: number,
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  try {
    const response = await deleteChannel(id)
    if (response.success) {
      toast.success(i18next.t(SUCCESS_MESSAGES.DELETED))
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    } else {
      handleServerError(response, i18next.t(ERROR_MESSAGES.DELETE_FAILED))
    }
  } catch (error) {
    handleServerError(error, i18next.t(ERROR_MESSAGES.DELETE_FAILED))
  }
}

/**
 * Update a specific channel field (e.g., priority, weight)
 */
export async function handleUpdateChannelField(
  id: number,
  fieldName: 'priority' | 'weight',
  value: number,
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<boolean> {
  const isCurrent = channelFieldWriteGuard(queryClient)
  try {
    const response = await updateChannel(id, { [fieldName]: value })
    if (!isCurrent()) return false
    if (response.success) {
      if (queryClient) {
        // Do not let a late detail GET undo this acknowledged field.
        const queryKey = channelsQueryKeys.detail(id)
        void queryClient.cancelQueries({ queryKey, exact: true })
        queryClient.setQueryData<GetChannelResponse>(queryKey, (cached) =>
          cached?.data
            ? { ...cached, data: { ...cached.data, [fieldName]: value } }
            : undefined
        )
        void queryClient.invalidateQueries({ queryKey, exact: true })
      }
      // Show success toast with field name
      const fieldLabel =
        fieldName.charAt(0).toUpperCase() + fieldName.slice(1).toLowerCase()
      toast.success(
        i18next.t('{{field}} updated to {{value}}', {
          field: i18next.t(fieldLabel),
          value,
        })
      )
      void invalidateChannelQueries(queryClient, {
        id,
        field: fieldName,
        value,
      })
      onSuccess?.()
      return true
    } else {
      handleServerError(response, i18next.t(ERROR_MESSAGES.UPDATE_FAILED))
    }
  } catch (error) {
    if (!isCurrent()) return false
    const status = getServerErrorStatus(error)
    if (queryClient && (status === 401 || status === 403)) {
      discardChannelFieldWrites(queryClient)
    }
    handleServerError(error, i18next.t(ERROR_MESSAGES.UPDATE_FAILED))
  }
  return false
}

/**
 * Update a specific field for all channels with a tag
 */
export async function handleUpdateTagField(
  tag: string,
  fieldName: 'priority' | 'weight',
  value: number,
  queryClient?: QueryClient,
  onSuccess?: () => void,
  displayTag?: string
): Promise<boolean> {
  try {
    const params = { tag, [fieldName]: value }
    const response = await editTagChannels(params)
    if (response.success) {
      // Show success toast with field name
      const fieldLabel =
        fieldName.charAt(0).toUpperCase() + fieldName.slice(1).toLowerCase()
      toast.success(
        i18next.t('{{field}} updated to {{value}} for tag: {{tag}}', {
          field: i18next.t(fieldLabel),
          value,
          tag: displayTag ?? tag,
        })
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
      return true
    } else {
      handleServerError(response, i18next.t(ERROR_MESSAGES.UPDATE_FAILED))
    }
  } catch (error) {
    handleServerError(error, i18next.t(ERROR_MESSAGES.UPDATE_FAILED))
  }
  return false
}

/**
 * Test channel connectivity
 */
export async function handleTestChannel(
  id: number,
  options?: {
    channelName?: string
    testModel?: string
    endpointType?: string
    stream?: boolean
    silent?: boolean
  },
  onTestComplete?: (
    success: boolean,
    responseTime?: number,
    error?: string,
    errorCode?: string
  ) => void
): Promise<void> {
  const payload =
    options && (options.testModel || options.endpointType || options.stream)
      ? {
          ...(options.testModel ? { model: options.testModel } : {}),
          ...(options.endpointType
            ? { endpoint_type: options.endpointType }
            : {}),
          ...(options.stream ? { stream: true } : {}),
        }
      : undefined

  try {
    const response = await testChannel(id, payload)
    const responseTime = getChannelTestResponseTime(response)
    const duration = formatChannelTestDuration(responseTime)
    const target = getChannelTestLabel(options)
    if (response.success) {
      if (!options?.silent) {
        toast.success(
          i18next.t('{{target}} test succeeded', { target }),
          duration
            ? {
                description: i18next.t('Response time: {{duration}}', {
                  duration,
                }),
              }
            : undefined
        )
      }
      onTestComplete?.(true, responseTime)
    } else {
      // Older servers may include the upstream payload in either field.
      const code =
        response.error_code &&
        [
          'channel_test_not_supported',
          'model_price_error',
          'do_request_failed',
          'bad_response',
          'bad_response_body',
          'bad_response_status_code',
          'channel:response_time_exceeded',
        ].includes(response.error_code)
          ? response.error_code
          : undefined
      const isNotSupported = code === 'channel_test_not_supported'
      const errorMsg = i18next.t(
        isNotSupported
          ? ERROR_MESSAGES.TEST_NOT_SUPPORTED
          : ERROR_MESSAGES.TEST_FAILED
      )
      const description =
        code && !isNotSupported ? `${errorMsg} (${code})` : errorMsg
      if (!options?.silent) {
        handleServerError(response, undefined, {
          title: i18next.t('{{target}} test failed', { target }),
          description,
        })
      }
      const details = [errorMsg]
      if (code && !isNotSupported) details.push(code)
      // Only gateway-generated IDs (UTC timestamp, prefix, random suffix).
      if (
        typeof response.request_id === 'string' &&
        /^\d{23}[A-Za-z0-9]{16}$/.test(response.request_id)
      ) {
        details.push(`${i18next.t('Request ID')} ${response.request_id}`)
      }
      onTestComplete?.(false, responseTime, details.join('\n'), code)
    }
  } catch (_error: unknown) {
    const errorMsg = i18next.t(ERROR_MESSAGES.TEST_FAILED)
    const target = getChannelTestLabel(options)
    if (!options?.silent) {
      handleServerError(_error, undefined, {
        title: i18next.t('{{target}} test failed', { target }),
        description: errorMsg,
      })
    }
    onTestComplete?.(false, undefined, errorMsg)
  }
}

/**
 * Copy a channel
 */
export async function handleCopyChannel(
  id: number,
  params: CopyChannelParams,
  queryClient?: QueryClient,
  onSuccess?: (newId: number) => void
): Promise<void> {
  try {
    const response = await copyChannel(id, params)
    if (response.success) {
      toast.success(i18next.t(SUCCESS_MESSAGES.COPIED))
      void invalidateChannelQueries(queryClient)
      onSuccess?.(response.data?.id ?? 0)
    } else {
      handleServerError(response, i18next.t('Failed to copy channel'))
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to copy channel'))
  }
}

// ============================================================================
// Batch Actions
// ============================================================================

/**
 * Batch delete channels
 */
export async function handleBatchDelete(
  ids: number[],
  queryClient?: QueryClient,
  onSuccess?: (deletedCount: number) => void
): Promise<void> {
  if (ids.length === 0) {
    toast.error(i18next.t('No channels selected'))
    return
  }

  try {
    const response = await batchDeleteChannels({ ids })
    if (response.success) {
      toast.success(
        i18next.t('{{count}} channel(s) deleted', {
          count: response.data || ids.length,
        })
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.(response.data || ids.length)
    } else {
      handleServerError(response, i18next.t(ERROR_MESSAGES.DELETE_FAILED))
    }
  } catch (error) {
    handleServerError(error, i18next.t(ERROR_MESSAGES.DELETE_FAILED))
  }
}

/**
 * Batch enable channels
 */
export async function handleBatchEnable(
  ids: number[],
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  if (ids.length === 0) {
    toast.error(i18next.t('No channels selected'))
    return
  }

  try {
    const response = await batchUpdateChannelStatus(ids, CHANNEL_STATUS.ENABLED)
    const successCount = response.success ? response.data || 0 : 0
    const failCount = ids.length - successCount

    if (successCount > 0) {
      toast.success(
        i18next.t('{{count}} channel(s) enabled', { count: successCount })
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    }

    if (!response.success) {
      handleServerError(response, i18next.t('Failed to enable channels'))
    } else if (failCount > 0) {
      toast.error(
        i18next.t('{{count}} channel(s) failed to enable', { count: failCount })
      )
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to enable channels'))
  }
}

/**
 * Batch disable channels
 */
export async function handleBatchDisable(
  ids: number[],
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  if (ids.length === 0) {
    toast.error(i18next.t('No channels selected'))
    return
  }

  try {
    const response = await batchUpdateChannelStatus(
      ids,
      CHANNEL_STATUS.MANUAL_DISABLED
    )
    const successCount = response.success ? response.data || 0 : 0
    const failCount = ids.length - successCount

    if (successCount > 0) {
      toast.success(
        i18next.t('{{count}} channel(s) disabled', { count: successCount })
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    }

    if (!response.success) {
      handleServerError(response, i18next.t('Failed to disable channels'))
    } else if (failCount > 0) {
      toast.error(
        i18next.t('{{count}} channel(s) failed to disable', {
          count: failCount,
        })
      )
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to disable channels'))
  }
}

/**
 * Batch set tag
 */
export async function handleBatchSetTag(
  ids: number[],
  tag: string | null,
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  if (ids.length === 0) {
    toast.error(i18next.t('No channels selected'))
    return
  }

  try {
    const response = await batchSetChannelTag({ ids, tag })
    if (response.success) {
      toast.success(i18next.t(SUCCESS_MESSAGES.TAG_SET))
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    } else {
      handleServerError(response, i18next.t('Failed to set tag'))
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to set tag'))
  }
}

// ============================================================================
// Tag-Based Actions
// ============================================================================

/**
 * Enable all channels with a tag
 */
export async function handleEnableTagChannels(
  tag: string,
  queryClient?: QueryClient,
  onSuccess?: () => void,
  displayTag?: string
): Promise<void> {
  try {
    const response = await enableTagChannels(tag)
    if (response.success) {
      toast.success(
        i18next.t('Enabled all channels with tag: {{tag}}', {
          tag: displayTag ?? tag,
        })
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    } else {
      handleServerError(response, i18next.t('Failed to enable tag channels'))
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to enable tag channels'))
  }
}

/**
 * Disable all channels with a tag
 */
export async function handleDisableTagChannels(
  tag: string,
  queryClient?: QueryClient,
  onSuccess?: () => void,
  displayTag?: string
): Promise<void> {
  try {
    const response = await disableTagChannels(tag)
    if (response.success) {
      toast.success(
        i18next.t('Disabled all channels with tag: {{tag}}', {
          tag: displayTag ?? tag,
        })
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    } else {
      handleServerError(response, i18next.t('Failed to disable tag channels'))
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to disable tag channels'))
  }
}

// ============================================================================
// System Actions
// ============================================================================

/**
 * Delete all disabled channels
 */
export async function handleDeleteAllDisabled(
  queryClient?: QueryClient,
  onSuccess?: (deletedCount: number) => void
): Promise<void> {
  try {
    const response = await deleteDisabledChannels()
    if (response.success) {
      toast.success(
        i18next.t('{{count}} disabled channel(s) deleted', {
          count: response.data || 0,
        })
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.(response.data || 0)
    } else {
      handleServerError(
        response,
        i18next.t('Failed to delete disabled channels')
      )
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to delete disabled channels'))
  }
}

/**
 * Repair channel consistency
 */
export async function handleFixAbilities(
  queryClient?: QueryClient,
  onSuccess?: (result: { success: number; fails: number }) => void
): Promise<void> {
  try {
    const response = await fixChannelAbilities()
    if (response.success && response.data) {
      toast.success(
        i18next.t(
          'Channel consistency repaired: {{success}} succeeded, {{fails}} failed',
          {
            success: response.data.success,
            fails: response.data.fails,
          }
        )
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.(response.data)
    } else {
      handleServerError(
        response,
        i18next.t('Failed to repair channel consistency')
      )
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to repair channel consistency'))
  }
}

/**
 * Test all enabled channels
 */
export async function handleTestAllChannels(
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  try {
    const response = await testAllChannels()
    if (response.success) {
      toast.success(
        i18next.t(
          'Testing all enabled channels started. Please refresh to see results.'
        )
      )
      void invalidateChannelQueries(queryClient)
      onSuccess?.()
    } else {
      handleServerError(
        response,
        i18next.t('Failed to start testing all channels')
      )
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to test all channels'))
  }
}

/** How often the progress of a balance update is checked. */
const BALANCE_UPDATE_POLL_MS = 5_000

/** Balance updates this page follows, so a second click adds no follower. */
const followedBalanceUpdates = new Set<string>()

/**
 * Follows an update of all balances until it ends. The list reloads whenever
 * more channels have been queried and once more at the end, which is then
 * reported. A failed progress check stops following after one last reload.
 */
async function followBalanceUpdate(
  taskId: string,
  queryClient?: QueryClient
): Promise<void> {
  const reloadList = () =>
    queryClient?.invalidateQueries({ queryKey: channelsQueryKeys.lists() })
  let reloadedAt = 0
  for (;;) {
    await new Promise((resolve) => setTimeout(resolve, BALANCE_UPDATE_POLL_MS))
    let task: ChannelBalanceTask | null | undefined
    try {
      const response = await getChannelBalanceTask(taskId)
      task = response.success ? response.data : null
    } catch {
      task = null
    }
    if (!task) {
      void reloadList()
      return
    }
    const processed = task.state?.processed ?? 0
    const ended = task.status === 'succeeded' || task.status === 'failed'
    if (ended || processed > reloadedAt) {
      reloadedAt = processed
      void reloadList()
    }
    if (task.status === 'succeeded') {
      toast.success(i18next.t('All balances updated'))
      return
    }
    if (task.status === 'failed') {
      toast.error(i18next.t('Balance update failed'), {
        description: task.error || undefined,
      })
      return
    }
  }
}

/**
 * Update balance for all enabled channels. The server runs the update in the
 * background; the list follows its progress until it ends. A run already in
 * progress is reported and followed the same way.
 */
export async function handleUpdateAllBalances(
  queryClient?: QueryClient,
  onSuccess?: () => void
): Promise<void> {
  try {
    const response = await updateAllChannelsBalance()
    if (!response.success) {
      handleServerError(response, i18next.t('Failed to update all balances'))
      return
    }
    if (response.data?.started === false) {
      toast.info(
        getServerMessage(response) ||
          i18next.t('A balance update is already running')
      )
    } else {
      toast.success(
        i18next.t(
          'Balances are updating in the background. The list will refresh on its own.'
        )
      )
      onSuccess?.()
    }
    const taskId = response.data?.task_id
    if (taskId && !followedBalanceUpdates.has(taskId)) {
      followedBalanceUpdates.add(taskId)
      void followBalanceUpdate(taskId, queryClient).finally(() =>
        followedBalanceUpdates.delete(taskId)
      )
    }
  } catch (error) {
    handleServerError(error, i18next.t('Failed to update all balances'))
  }
}
