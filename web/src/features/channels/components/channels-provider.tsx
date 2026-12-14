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
/* eslint-disable react-refresh/only-export-components */
import { useQueryClient } from '@tanstack/react-query'
import type { OnChangeFn, SortingState } from '@tanstack/react-table'
import React, {
  createContext,
  useContext,
  useState,
  useCallback,
  useMemo,
  useEffect,
} from 'react'

import { getServerErrorStatus } from '@/lib/server-error-message'

import { useChannelUpstreamUpdates } from '../hooks/use-channel-upstream-updates'
import { channelsQueryKeys, discardChannelFieldWrites } from '../lib'
import type { Channel } from '../types'

// ============================================================================
// Types
// ============================================================================

export type ProviderLayoutMode = 'tree' | 'table' | 'card'

const PROVIDER_LAYOUT_STORAGE_KEY = 'channels:provider-layout:v2'

function readStoredProviderLayout(): ProviderLayoutMode {
  if (typeof window === 'undefined') {
    return 'tree'
  }
  try {
    const raw = window.localStorage.getItem(PROVIDER_LAYOUT_STORAGE_KEY)
    if (raw === 'tree' || raw === 'table' || raw === 'card') {
      return raw
    }
  } catch {
    // Ignore storage read errors in restricted environments.
  }
  return 'tree'
}

type DialogType =
  | 'create-channel'
  | 'update-channel'
  | 'test-channel'
  | 'balance-query'
  | 'fetch-models'
  | 'ollama-models'
  | 'inference-status'
  | 'multi-key-manage'
  | 'tag-batch-edit'
  | 'edit-tag'
  | 'copy-channel'
  | null

type UpstreamUpdateState = ReturnType<typeof useChannelUpstreamUpdates>

type ChannelsContextType = {
  providerSearch: ReturnType<typeof usePrivateChannelSearch>
  open: DialogType
  setOpen: (open: DialogType) => void
  currentRow: Channel | null
  setCurrentRow: (row: Channel | null) => void
  currentTag: string | null
  setCurrentTag: (tag: string | null) => void
  providerLayout: ProviderLayoutMode
  setProviderLayout: (layout: ProviderLayoutMode) => void
  enableTagMode: boolean
  setEnableTagMode: (enabled: boolean) => void
  sorting: SortingState
  setSorting: OnChangeFn<SortingState>
  batchMode: boolean
  setBatchMode: (enabled: boolean) => void
  sensitiveVisible: boolean
  setSensitiveVisible: (visible: boolean) => void
  priorityActionContainer: HTMLDivElement | null
  setPriorityActionContainer: (container: HTMLDivElement | null) => void
  upstream: UpstreamUpdateState
}

// ============================================================================
// Context
// ============================================================================

const ChannelsContext = createContext<ChannelsContextType | undefined>(
  undefined
)

// ============================================================================
// Provider
// ============================================================================

// A keyword may be a credential. An opaque ID keeps concurrent queries
// distinct without putting the text in query keys or browser history.
export function usePrivateChannelSearch() {
  const [search, setSearch] = useState({ keyword: '', id: '' })
  const setKeyword = useCallback((text: string) => {
    const keyword = text.trim()
    const id = keyword
      ? crypto.getRandomValues(new Uint32Array(4)).join('-')
      : ''
    setSearch((prev) => (prev.keyword === keyword ? prev : { keyword, id }))
  }, [])
  return useMemo(() => ({ search, setKeyword }), [search, setKeyword])
}

export function ChannelsProvider({ children }: { children: React.ReactNode }) {
  const providerSearch = usePrivateChannelSearch()
  const [open, setOpen] = useState<DialogType>(null)
  const [currentRow, setCurrentRow] = useState<Channel | null>(null)
  const [currentTag, setCurrentTag] = useState<string | null>(null)
  const [providerLayout, setProviderLayoutState] = useState<ProviderLayoutMode>(
    readStoredProviderLayout
  )
  const setProviderLayout = useCallback((layout: ProviderLayoutMode) => {
    setProviderLayoutState(layout)
    if (typeof window === 'undefined') return
    try {
      window.localStorage.setItem(PROVIDER_LAYOUT_STORAGE_KEY, layout)
    } catch {
      // Ignore storage write errors in private mode.
    }
  }, [])
  const enableTagMode = providerLayout === 'tree'
  const setEnableTagMode = useCallback(
    (enabled: boolean) => {
      setProviderLayout(enabled ? 'tree' : 'table')
    },
    [setProviderLayout]
  )
  const [sorting, setSorting] = useState<SortingState>(() => [
    {
      id:
        localStorage.getItem('channels-id-sort') === 'true' ? 'id' : 'priority',
      desc: true,
    },
  ])
  const idSort = sorting[0]?.id === 'id'
  useEffect(() => {
    // Retain the existing ID-sort preference for returning users.
    localStorage.setItem('channels-id-sort', String(idSort))
  }, [idSort])
  const [batchMode, setBatchMode] = useState(false)
  const [sensitiveVisible, setSensitiveVisible] = useState(true)
  const [priorityActionContainer, setPriorityActionContainer] =
    useState<HTMLDivElement | null>(null)

  const queryClient = useQueryClient()
  const refreshChannels = useCallback(async () => {
    await queryClient.invalidateQueries({ queryKey: channelsQueryKeys.all })
  }, [queryClient])
  const upstream = useChannelUpstreamUpdates(refreshChannels)
  const closeUpstreamModal = upstream.closeModal

  // A denied ChannelRead invalidates every filter and view, including queries
  // that are still fresh. Cancel first so a late response cannot restore rows.
  useEffect(
    () =>
      queryClient.getQueryCache().subscribe((event) => {
        if (event.type !== 'updated' || event.action.type !== 'error') return
        if (!event.query.meta?.channelRead) return
        const status = getServerErrorStatus(event.action.error)
        if (status !== 401 && status !== 403) return

        discardChannelFieldWrites(queryClient)
        setOpen(null)
        setCurrentRow(null)
        setCurrentTag(null)
        setBatchMode(false)
        closeUpstreamModal()
        void queryClient.cancelQueries({ queryKey: channelsQueryKeys.all })
        queryClient.setQueriesData(
          { queryKey: channelsQueryKeys.lists() },
          null
        )
        queryClient.setQueriesData(
          { queryKey: channelsQueryKeys.modelRoutings() },
          null
        )
        queryClient.removeQueries({ queryKey: channelsQueryKeys.details() })
        void queryClient.cancelQueries({ queryKey: ['channel-ops'] })
        queryClient.setQueriesData({ queryKey: ['channel-ops'] }, null)
      }),
    [queryClient, closeUpstreamModal]
  )

  const value = useMemo<ChannelsContextType>(
    () => ({
      providerSearch,
      open,
      setOpen,
      currentRow,
      setCurrentRow,
      currentTag,
      setCurrentTag,
      providerLayout,
      setProviderLayout,
      enableTagMode,
      setEnableTagMode,
      sorting,
      setSorting,
      batchMode,
      setBatchMode,
      sensitiveVisible,
      setSensitiveVisible,
      priorityActionContainer,
      setPriorityActionContainer,
      upstream,
    }),
    [
      providerSearch,
      open,
      currentRow,
      currentTag,
      providerLayout,
      setProviderLayout,
      enableTagMode,
      setEnableTagMode,
      sorting,
      batchMode,
      sensitiveVisible,
      priorityActionContainer,
      upstream,
    ]
  )

  return (
    <ChannelsContext.Provider value={value}>
      {children}
    </ChannelsContext.Provider>
  )
}

// ============================================================================
// Hook
// ============================================================================

export function useChannels() {
  const context = useContext(ChannelsContext)
  if (!context) {
    throw new Error('useChannels must be used within ChannelsProvider')
  }
  return context
}
