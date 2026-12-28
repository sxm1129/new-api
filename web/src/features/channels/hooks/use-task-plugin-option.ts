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
import { useQuery } from '@tanstack/react-query'
import { useMemo } from 'react'

import {
  ADMIN_PERMISSION_ACTIONS,
  ADMIN_PERMISSION_RESOURCES,
  hasPermission,
} from '@/lib/admin-permissions'
import { modelRegexPattern } from '@/lib/model-rule'
import { requireServerSuccess } from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import {
  getTaskPluginOptions,
  type PluginRelayRoute,
  type TaskPluginOption,
} from '../api'
import {
  BUILTIN_HYBRID_TASK_CHANNEL_TYPES,
  CHANNEL_TYPE_TASK_PLUGIN,
  MODEL_FETCHABLE_TYPES,
  TESTABLE_PLUGIN_RELAY_PATHS,
  UNSUPPORTED_TEST_CHANNEL_TYPES,
} from '../constants'
import { parseChannelSettings, parseModelsList } from '../lib/channel-utils'
import type { Channel } from '../types'

const EMPTY_PLUGINS: TaskPluginOption[] = []

/** Whether the user may read the plugin options, which only binding needs. */
function useCanBindTaskPlugins() {
  const user = useAuthStore((s) => s.auth.user)
  return hasPermission(
    user,
    ADMIN_PERMISSION_RESOURCES.TASK_PLUGIN,
    ADMIN_PERMISSION_ACTIONS.BIND
  )
}

function useTaskPluginOptionsQuery(enabled: boolean) {
  return useQuery({
    queryKey: ['task-plugin-options'],
    queryFn: async () => requireServerSuccess(await getTaskPluginOptions()),
    enabled,
    staleTime: 60 * 1000,
  })
}

export function parsePluginRouteToggles(
  rawSettings?: string | null
): Record<string, boolean> {
  if (!rawSettings) return {}
  try {
    const parsed: unknown = JSON.parse(rawSettings)
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      return {}
    }
    const routes = (parsed as { plugin_routes?: unknown }).plugin_routes
    if (!routes || typeof routes !== 'object' || Array.isArray(routes)) {
      return {}
    }
    const toggles: Record<string, boolean> = {}
    for (const [key, value] of Object.entries(routes)) {
      if (typeof value === 'boolean') {
        toggles[key] = value
      }
    }
    return toggles
  } catch {
    return {}
  }
}

function parseModelMapping(rawMapping?: string | null): Record<string, string> {
  if (!rawMapping) return {}
  try {
    const parsed: unknown = JSON.parse(rawMapping)
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      return {}
    }
    const mapping: Record<string, string> = {}
    for (const [key, value] of Object.entries(parsed)) {
      if (typeof value === 'string') {
        mapping[key] = value
      }
    }
    return mapping
  } catch {
    return {}
  }
}

function followModelMapping(
  mapping: Record<string, string>,
  modelName: string
): string {
  let current = modelName.trim()
  const visited = new Set<string>()
  while (current && !visited.has(current)) {
    visited.add(current)
    const next = mapping[current]?.trim()
    if (!next || next === current) {
      return current
    }
    current = next
  }
  return current
}

function routeAcceptsModel(route: PluginRelayRoute, candidate: string): boolean {
  const rules = (route.models ?? [])
    .map((rule) => rule.trim())
    .filter((rule) => rule.length > 0)
  if (rules.length === 0) return true
  const trimmedCandidate = candidate.trim()
  const lowerCandidate = trimmedCandidate.toLowerCase()
  for (const rule of rules) {
    const pattern = modelRegexPattern(rule)
    if (pattern !== null) {
      try {
        if (new RegExp(pattern).test(trimmedCandidate)) {
          return true
        }
      } catch {
        // Conservatively allow Go-specific regex syntax (e.g. inline (?i)) so the server decides.
        return true
      }
      continue
    }
    if (rule.toLowerCase() === lowerCandidate) {
      return true
    }
  }
  return false
}

function enabledTestableRoutes(
  relayRoutes: PluginRelayRoute[],
  toggles: Record<string, boolean>
): PluginRelayRoute[] {
  return relayRoutes.filter((route) => {
    const enabled =
      route.key in toggles ? toggles[route.key] : route.default_enabled
    return (
      enabled && TESTABLE_PLUGIN_RELAY_PATHS.has(route.incoming_path.trim())
    )
  })
}

function isBuiltInSyncImageTestModel(
  channelType: number,
  modelName: string
): boolean {
  const folded = modelName.trim().toLowerCase()
  if (!folded) return false
  if (channelType === 45) {
    return folded.includes('seedream')
  }
  if (channelType === 35) {
    return folded.startsWith('minimax-h3-image') || folded.startsWith('image-01')
  }
  return false
}

function isBuiltInModelTaskPluginOnly(
  channelType: number,
  plugins: TaskPluginOption[],
  candidates: string[]
): boolean {
  if (candidates.length === 0) return false
  for (const candidate of candidates) {
    if (isBuiltInSyncImageTestModel(channelType, candidate)) {
      return false
    }
  }
  const boundPlugins = plugins.filter(
    (item) => item.task !== false && item.channelTypes?.includes(channelType)
  )
  if (boundPlugins.length === 0) return false
  const foldedCandidates = new Set(
    candidates.map((item) => item.trim().toLowerCase()).filter(Boolean)
  )
  for (const plugin of boundPlugins) {
    for (const declared of plugin.models) {
      if (foldedCandidates.has(declared.trim().toLowerCase())) {
        return true
      }
    }
  }
  return false
}

export type TestableChannelLike = Pick<Channel, 'type'> & {
  setting?: string | null
  settings?: string | null
  models?: string | null
  model_mapping?: string | null
  test_model?: string | null
  task_plugin_key?: string | null
  plugin_routes?: Record<string, boolean> | null
}

function evaluateChannelModelTestable(params: {
  channel: TestableChannelLike
  isTaskPlugin: boolean
  pluginKey?: string
  canBind: boolean
  pluginsLoaded: boolean
  plugins: TaskPluginOption[]
  toggles: Record<string, boolean>
  mapping: Record<string, string>
  modelName: string
  upstreamModel?: string
}): boolean {
  const { channel, isTaskPlugin, pluginKey, canBind, pluginsLoaded, plugins } =
    params
  if (UNSUPPORTED_TEST_CHANNEL_TYPES.has(channel.type)) {
    return false
  }
  const trimmedModel = params.modelName.trim()
  const candidates = trimmedModel ? [trimmedModel] : []
  const mapped = trimmedModel
    ? followModelMapping(params.mapping, trimmedModel)
    : ''
  if (mapped && mapped !== trimmedModel) {
    candidates.push(mapped)
  }
  const trimmedUpstream = params.upstreamModel?.trim()
  if (trimmedUpstream && !candidates.includes(trimmedUpstream)) {
    candidates.push(trimmedUpstream)
  }

  if (!isTaskPlugin) {
    if (!BUILTIN_HYBRID_TASK_CHANNEL_TYPES.has(channel.type)) {
      return true
    }
    if (!canBind || !pluginsLoaded) {
      return true
    }
    return !isBuiltInModelTaskPluginOnly(channel.type, plugins, candidates)
  }

  if (!pluginKey) {
    return false
  }
  if (!canBind || !pluginsLoaded) {
    return true
  }
  const plugin = plugins.find((item) => item.key === pluginKey)
  if (!plugin || plugin.provider !== true) {
    return false
  }
  if (plugin.relayRoutes && plugin.relayRoutes.length > 0) {
    const routes = enabledTestableRoutes(plugin.relayRoutes, params.toggles)
    if (routes.length === 0) {
      return false
    }
    if (candidates.length === 0) {
      return routes.some((route) => routeAcceptsModel(route, 'gpt-4o-mini'))
    }
    return candidates.some((candidate) =>
      routes.some((route) => routeAcceptsModel(route, candidate))
    )
  }
  return (plugin.relayPaths ?? []).some((path) =>
    TESTABLE_PLUGIN_RELAY_PATHS.has(path.trim())
  )
}

/**
 * Per-model testability helper and enabled relay paths for a channel (used by
 * ChannelTestDialog so hybrid channels disable/skip untestable task models and
 * respect per-channel plugin_routes toggles).
 */
export function useChannelModelTestability(channel: TestableChannelLike) {
  const canBind = useCanBindTaskPlugins()
  const isTaskPlugin = channel.type === CHANNEL_TYPE_TASK_PLUGIN
  const isHybridBuiltIn = BUILTIN_HYBRID_TASK_CHANNEL_TYPES.has(channel.type)
  const pluginKey = useMemo(() => {
    if (!isTaskPlugin) return undefined
    return (
      channel.task_plugin_key?.trim() ||
      parseChannelSettings(channel.setting)?.task_plugin_key?.trim() ||
      undefined
    )
  }, [isTaskPlugin, channel.task_plugin_key, channel.setting])
  const shouldFetchPlugins =
    canBind && ((isTaskPlugin && Boolean(pluginKey)) || isHybridBuiltIn)
  const pluginOptionsQuery = useTaskPluginOptionsQuery(shouldFetchPlugins)
  const plugins = pluginOptionsQuery.data ?? EMPTY_PLUGINS

  const toggles = useMemo(
    () => channel.plugin_routes ?? parsePluginRouteToggles(channel.settings),
    [channel.plugin_routes, channel.settings]
  )
  const mapping = useMemo(
    () => parseModelMapping(channel.model_mapping),
    [channel.model_mapping]
  )

  const enabledRelayPaths = useMemo<string[] | undefined>(() => {
    if (!isTaskPlugin || !pluginKey || !canBind || !pluginOptionsQuery.isSuccess) {
      return undefined
    }
    const plugin = plugins.find((item) => item.key === pluginKey)
    if (!plugin) return undefined
    if (plugin.relayRoutes && plugin.relayRoutes.length > 0) {
      const activePaths: string[] = []
      for (const route of plugin.relayRoutes) {
        const enabled =
          route.key in toggles ? toggles[route.key] : route.default_enabled
        const trimmedPath = route.incoming_path.trim()
        if (enabled && trimmedPath && !activePaths.includes(trimmedPath)) {
          activePaths.push(trimmedPath)
        }
      }
      return activePaths
    }
    return plugin.relayPaths ?? undefined
  }, [
    isTaskPlugin,
    pluginKey,
    canBind,
    pluginOptionsQuery.isSuccess,
    plugins,
    toggles,
  ])

  const isModelTestable = useMemo(
    () => (modelName: string, upstreamModel?: string) =>
      evaluateChannelModelTestable({
        channel,
        isTaskPlugin,
        pluginKey,
        canBind,
        pluginsLoaded: pluginOptionsQuery.isSuccess,
        plugins,
        toggles,
        mapping,
        modelName,
        upstreamModel,
      }),
    [
      channel,
      isTaskPlugin,
      pluginKey,
      canBind,
      pluginOptionsQuery.isSuccess,
      plugins,
      toggles,
      mapping,
    ]
  )

  return {
    isModelTestable,
    enabledRelayPaths,
  }
}

/**
 * Whether a saved channel supports connection testing: false for built-in
 * asynchronous/task channel types, built-in channels configured exclusively
 * with task-plugin-only models, and Type 61 task plugin channels without an
 * enabled testable relay route. Without bind permission or while plugin
 * options are unavailable, the action stays enabled and the server answers.
 */
export function useChannelTestable(
  channel: TestableChannelLike,
  options?: { model?: string; upstreamModel?: string }
): boolean {
  const { isModelTestable } = useChannelModelTestability(channel)

  if (UNSUPPORTED_TEST_CHANNEL_TYPES.has(channel.type)) {
    return false
  }
  const targetModel = options?.model?.trim()
  if (targetModel) {
    return isModelTestable(targetModel, options?.upstreamModel)
  }

  const configuredModels = parseModelsList(channel.models ?? '')
  const testModel = channel.test_model?.trim()
  if (testModel && !configuredModels.includes(testModel)) {
    configuredModels.unshift(testModel)
  }
  if (configuredModels.length > 0) {
    return configuredModels.some((modelName) => isModelTestable(modelName))
  }
  return isModelTestable('')
}

/**
 * The plugin option for a plugin key, from the plugin options the channel
 * pages share. Undefined without a key or without the bind permission.
 */
export function useTaskPluginOption(pluginKey?: string) {
  const canBind = useCanBindTaskPlugins()
  const query = useTaskPluginOptionsQuery(Boolean(pluginKey) && canBind)
  return query.data?.find((item) => item.key === pluginKey)
}

/**
 * Whether a saved channel can list its upstream models: a fetchable channel
 * type, or a plugin channel whose plugin has relay routes. Without the bind
 * permission a plugin's routes are unknown, so the action stays and the
 * server answers whether the plugin can list models.
 */
export function useChannelModelFetchable(
  channel: Pick<Channel, 'type' | 'setting'>
) {
  const canBind = useCanBindTaskPlugins()
  const pluginKey =
    channel.type === CHANNEL_TYPE_TASK_PLUGIN
      ? parseChannelSettings(channel.setting)?.task_plugin_key
      : undefined
  const plugin = useTaskPluginOption(pluginKey)
  if (MODEL_FETCHABLE_TYPES.has(channel.type)) return true
  if (!pluginKey) return false
  return !canBind || plugin?.provider === true
}

/**
 * Whether a channel's balance can be queried: always for a built-in channel
 * type, which the server answers for, and for a plugin channel only when its
 * plugin can query one. Without the bind permission the plugin's abilities
 * are unknown, so the action stays and the server answers.
 */
export function useChannelBalanceQueryable(
  channel: Pick<Channel, 'type' | 'setting'>
) {
  const canBind = useCanBindTaskPlugins()
  const pluginKey =
    channel.type === CHANNEL_TYPE_TASK_PLUGIN
      ? parseChannelSettings(channel.setting)?.task_plugin_key
      : undefined
  const plugin = useTaskPluginOption(pluginKey)
  return (
    channel.type !== CHANNEL_TYPE_TASK_PLUGIN ||
    !canBind ||
    plugin?.balance === true
  )
}
