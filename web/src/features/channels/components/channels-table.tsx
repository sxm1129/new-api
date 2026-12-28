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
import { getRouteApi } from '@tanstack/react-router'
import type {
  ColumnFiltersState,
  OnChangeFn,
  SortingState,
  Row,
  ColumnDef,
} from '@tanstack/react-table'
import {
  Eye,
  EyeOff,
  FolderTree,
  LayoutGrid,
  RefreshCw,
  Table2,
} from 'lucide-react'
import { useState, useMemo, useEffect, useCallback } from 'react'
import { createPortal } from 'react-dom'
import { useTranslation } from 'react-i18next'

import {
  DISABLED_ROW_DESKTOP,
  DISABLED_ROW_MOBILE,
  DataTablePage,
  DataTablePagination,
  DataTableToolbar,
  useDebouncedColumnFilter,
  useDataTable,
} from '@/components/data-table'
import { ErrorState } from '@/components/error-state'
import { PageFooterPortal } from '@/components/layout/components/page-footer'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { useMediaQuery } from '@/hooks'
import { useTableUrlState } from '@/hooks/use-table-url-state'
import { hasPermission } from '@/lib/admin-permissions'
import { requireServerSuccess } from '@/lib/server-error-message'
import { cn } from '@/lib/utils'
import { useAuthStore } from '@/stores/auth-store'

import { getChannels, searchChannels } from '../api'
import {
  DEFAULT_PAGE_SIZE,
  CHANNEL_STATUS,
  CHANNEL_STATUS_OPTIONS,
} from '../constants'
import { useChannelPriorityDrag } from '../hooks/use-channel-priority-drag'
import { useChannelPriorityOrder } from '../hooks/use-channel-priority-order'
import {
  channelsQueryKeys,
  channelGroupOptions,
  channelSnapshotMeta,
  getChannelGroupFilterOptionLabel,
  getChannelTableRowId,
  isTagAggregateRow,
  getChannelTypeLabel,
} from '../lib'
import type { Channel, ChannelSortBy, SearchChannelsResponse } from '../types'
import { ChannelCard } from './channel-card'
import { ChannelPriorityContext } from './channel-priority-context'
import {
  ChannelPriorityHandle,
  ChannelPriorityModeToggle,
  ChannelPriorityStatus,
} from './channel-priority-controls'
import { ChannelPriorityDropHint } from './channel-priority-drop-hint'
import { ChannelTypeLogo } from './channel-type-badge'
import {
  readStoredChannelStatusFilter,
  syncChannelStatusFilterStorage,
  useChannelsColumns,
} from './channels-columns'
import { useChannels, type ProviderLayoutMode } from './channels-provider'
import { DataTableBulkActions } from './data-table-bulk-actions'
import { ProviderGroupTree } from './provider-group-tree'

const route = getRouteApi('/_authenticated/channels/')
const CHANNELS_COLUMN_VISIBILITY_STORAGE_KEY = 'channels:column-visibility:v2'
const CHANNELS_COLUMN_SIZING_STORAGE_KEY = 'channels:column-sizing'

const CHANNEL_SORTABLE_COLUMNS = new Set<ChannelSortBy>([
  'id',
  'name',
  'priority',
  'balance',
  'response_time',
  'test_time',
])

function isDisabledChannelRow(channel: Channel) {
  return (
    !isTagAggregateRow(channel) && channel.status !== CHANNEL_STATUS.ENABLED
  )
}

export function ChannelsTable() {
  const { t } = useTranslation()
  const {
    providerSearch,
    providerLayout,
    setProviderLayout,
    enableTagMode,
    sorting,
    setSorting,
    batchMode,
    sensitiveVisible,
    setSensitiveVisible,
    priorityActionContainer,
  } = useChannels()
  const isMobile = useMediaQuery('(max-width: 640px)')
  const routeNavigate = route.useNavigate()

  const idSort = sorting[0]?.id === 'id'
  const isTreeLayout = providerLayout === 'tree'

  const handleModelDrillDown = useCallback(
    (modelName: string) => {
      const trimmed = modelName.trim()
      if (!trimmed) return
      void routeNavigate({
        search: (prev) => ({
          ...prev,
          view: 'model-routing',
          model: trimmed,
          vendor: '',
          singlePointOnly: false,
          disabledOnly: false,
          page: undefined,
        }),
      })
    },
    [routeNavigate]
  )

  // URL state management
  const {
    columnFilters,
    onColumnFiltersChange,
    pagination,
    onPaginationChange,
    ensurePageInRange,
  } = useTableUrlState({
    search: route.useSearch(),
    navigate: routeNavigate,
    pagination: {
      defaultPage: 1,
      defaultPageSize: isMobile ? 10 : DEFAULT_PAGE_SIZE,
    },
    globalFilter: { enabled: false },
    columnFilters: [
      {
        columnId: 'status',
        searchKey: 'status',
        type: 'array',
        deserialize: (value) => {
          if (value !== undefined) return value
          const stored = readStoredChannelStatusFilter()
          return stored ? [stored] : []
        },
      },
      { columnId: 'type', searchKey: 'type', type: 'array' },
      { columnId: 'group', searchKey: 'group', type: 'array' },
      { columnId: 'model', searchKey: 'model', type: 'string' },
    ],
  })

  const globalFilter = providerSearch.search.keyword
  const onGlobalFilterChange: OnChangeFn<string> = (updater) => {
    providerSearch.setKeyword(
      typeof updater === 'function' ? updater(globalFilter) : updater
    )
    if (pagination.pageIndex > 0) {
      onPaginationChange({ ...pagination, pageIndex: 0 })
    }
  }

  const handleColumnFiltersChange: OnChangeFn<ColumnFiltersState> = (
    updater
  ) => {
    onColumnFiltersChange((previous) => {
      const next = typeof updater === 'function' ? updater(previous) : updater
      const status = next.find((f) => f.id === 'status')?.value as
        | string[]
        | undefined
      syncChannelStatusFilterStorage(status?.[0])
      return next
    })
  }

  // Extract filters from column filters
  const statusFilter =
    (columnFilters.find((f) => f.id === 'status')?.value as string[]) || []
  const typeFilter = useMemo(
    () => (columnFilters.find((f) => f.id === 'type')?.value as string[]) || [],
    [columnFilters]
  )
  const groupFilter =
    (columnFilters.find((f) => f.id === 'group')?.value as string[]) || []
  const {
    value: modelFilter,
    inputValue: modelFilterInput,
    onChange: onModelFilterInputChange,
    onCompositionStart: onModelFilterCompositionStart,
    onCompositionEnd: onModelFilterCompositionEnd,
    resetInput: resetModelFilterInput,
  } = useDebouncedColumnFilter({
    columnFilters,
    columnId: 'model',
    onColumnFiltersChange,
  })

  // Determine whether to use search or regular list API
  const shouldSearch = Boolean(globalFilter?.trim() || modelFilter.trim())

  const sortParams = useMemo(() => {
    const activeSort = sorting[0]
    if (
      !activeSort ||
      !CHANNEL_SORTABLE_COLUMNS.has(activeSort.id as ChannelSortBy)
    ) {
      return {}
    }

    return {
      sort_by: activeSort.id as ChannelSortBy,
      sort_order: activeSort.desc ? 'desc' : 'asc',
    } as const
  }, [sorting])

  const handleSortingChange: OnChangeFn<SortingState> = (updater) => {
    setSorting(updater)
    if (pagination.pageIndex > 0) {
      onPaginationChange({ ...pagination, pageIndex: 0 })
    }
  }

  // Fetch groups for filter
  const groupsQuery = useQuery(channelGroupOptions)
  const groupsData = groupsQuery.data

  const groupOptions = useMemo(
    () =>
      (groupsData?.data || []).map((g) => ({
        label: getChannelGroupFilterOptionLabel(g, t),
        value: g,
      })),
    [groupsData, t]
  )

  // Fetch channels data
  // eslint-disable-next-line @tanstack/query/exhaustive-deps
  const { data, isLoading, isFetching, isError, isPlaceholderData, refetch } =
    useQuery<SearchChannelsResponse | null>({
      queryKey: channelsQueryKeys.list({
        searchId: providerSearch.search.id,
        model: modelFilter,
        group:
          groupFilter.length > 0 && !groupFilter.includes('all')
            ? groupFilter[0]
            : undefined,
        status:
          statusFilter.length > 0 && !statusFilter.includes('all')
            ? statusFilter[0]
            : undefined,
        type:
          typeFilter.length > 0 && !typeFilter.includes('all')
            ? Number(typeFilter[0])
            : undefined,
        tag_mode: enableTagMode,
        include_untagged: isTreeLayout,
        id_sort: idSort,
        ...sortParams,
        p: pagination.pageIndex + 1,
        page_size: pagination.pageSize,
      }),
      meta: channelSnapshotMeta,
      queryFn: async () => {
        if (shouldSearch) {
          return requireServerSuccess(
            await searchChannels({
              keyword: globalFilter,
              model: modelFilter,
              group:
                groupFilter.length > 0 && !groupFilter.includes('all')
                  ? groupFilter[0]
                  : undefined,
              status:
                statusFilter.length > 0 && !statusFilter.includes('all')
                  ? statusFilter[0]
                  : undefined,
              type:
                typeFilter.length > 0 && !typeFilter.includes('all')
                  ? Number(typeFilter[0])
                  : undefined,
              tag_mode: enableTagMode,
              include_untagged: isTreeLayout,
              id_sort: idSort,
              ...sortParams,
              p: pagination.pageIndex + 1,
              page_size: pagination.pageSize,
            })
          )
        }
        return requireServerSuccess(
          await getChannels({
            group:
              groupFilter.length > 0 && !groupFilter.includes('all')
                ? groupFilter[0]
                : undefined,
            status:
              statusFilter.length > 0 && !statusFilter.includes('all')
                ? statusFilter[0]
                : undefined,
            type:
              typeFilter.length > 0 && !typeFilter.includes('all')
                ? Number(typeFilter[0])
                : undefined,
            tag_mode: enableTagMode,
            include_untagged: isTreeLayout,
            id_sort: idSort,
            ...sortParams,
            p: pagination.pageIndex + 1,
            page_size: pagination.pageSize,
          })
        )
      },
      gcTime: globalFilter ? 0 : undefined,
      placeholderData: (previousData) => previousData,
    })

  const readOnlySnapshot = isError || isPlaceholderData || data === null
  const selectionEnabled = batchMode && !readOnlySnapshot
  const rawChannels = useMemo(() => data?.data?.items || [], [data])
  const totalCount = data?.data?.total || 0
  const typeCounts = data?.data?.type_counts

  const user = useAuthStore((state) => state.auth.user)
  const sortField = (sorting[0]?.id ??
    (idSort ? 'id' : 'priority')) as ChannelSortBy
  const sortDesc = sorting[0]?.desc ?? true
  const [reorderEnabled, setReorderEnabled] = useState(false)
  const canReorder =
    !readOnlySnapshot &&
    sortField === 'priority' &&
    !isTreeLayout &&
    hasPermission(user, 'channel', 'write')
  const reorderActive = reorderEnabled && canReorder
  useEffect(() => {
    if (!canReorder) setReorderEnabled(false)
  }, [canReorder])
  const reorderScope = JSON.stringify([
    providerLayout,
    reorderActive,
    sorting,
    idSort,
    enableTagMode,
    columnFilters,
    providerSearch.search.id,
    pagination,
    rawChannels.map((channel) => [channel.id, channel.priority]),
  ])
  const priorityOrder = useChannelPriorityOrder({
    channels: rawChannels,
    desc: sortDesc,
    scope: reorderScope,
    enabled: reorderActive,
  })
  const drag = useChannelPriorityDrag({
    items: rawChannels,
    desc: sortDesc,
    enabled: reorderActive && !priorityOrder.saving && !isFetching,
    scope: reorderScope,
    begin: priorityOrder.begin,
    select: priorityOrder.select,
    commit: priorityOrder.commit,
    cancel: priorityOrder.cancel,
    previewStore: priorityOrder.previewStore,
  })
  let dragReason: 'sort' | 'tag' | 'permission' | 'busy' | null = null
  if (sortField !== 'priority') dragReason = 'sort'
  else if (isTreeLayout) dragReason = 'tag'
  else if (!hasPermission(user, 'channel', 'write')) dragReason = 'permission'
  else if (priorityOrder.saving || isFetching) dragReason = 'busy'

  const dragControls = useMemo(
    () => ({ reason: dragReason, start: drag.start, keyDown: drag.keyDown }),
    [dragReason, drag.start, drag.keyDown]
  )

  // Reuse the same handle cell in the table and channel cards.
  const baseColumns = useChannelsColumns({
    enableSelection: selectionEnabled,
    readOnly: readOnlySnapshot,
    onModelClick: handleModelDrillDown,
  })
  const columns = useMemo<ColumnDef<Channel>[]>(
    () =>
      reorderActive
        ? [
            {
              id: 'reorder',
              header: '',
              size: 40,
              minSize: 40,
              maxSize: 40,
              enableSorting: false,
              enableHiding: false,
              enableResizing: false,
              meta: { mobileHidden: true },
              cell: ({ row }) => <ChannelPriorityHandle id={row.original.id} />,
            },
            ...baseColumns,
          ]
        : baseColumns,
    [baseColumns, reorderActive]
  )

  // React Table instance (also manages pagination, filters, and bulk selection for tree layout)
  const { table } = useDataTable({
    data: priorityOrder.items,
    columns,
    totalCount,
    sorting,
    initialColumnVisibility: {
      tag: true,
      cost: true,
      models: true,
    },
    columnVisibilityStorageKey: CHANNELS_COLUMN_VISIBILITY_STORAGE_KEY,
    columnSizingStorageKey: isMobile
      ? false
      : CHANNELS_COLUMN_SIZING_STORAGE_KEY,
    columnFilters,
    pagination,
    globalFilter,
    enableRowSelection: selectionEnabled
      ? (row: Row<Channel>) => !isTagAggregateRow(row.original)
      : false,
    onSortingChange: handleSortingChange,
    onColumnFiltersChange: handleColumnFiltersChange,
    onPaginationChange,
    onGlobalFilterChange,
    getRowId: getChannelTableRowId,
    manualPagination: true,
    manualSorting: true,
    manualFiltering: true,
    enableColumnResizing: !isMobile,
    ensurePageInRange,
  })

  useEffect(() => {
    if (!selectionEnabled) {
      table.resetRowSelection()
    }
  }, [selectionEnabled, table])

  const rowSelectionState = table.getState().rowSelection
  const selectedIds = useMemo(() => {
    const ids = new Set<number>()
    for (const [key, selected] of Object.entries(rowSelectionState)) {
      if (!selected) continue
      const match = /^channel:(\d+)$/.exec(key)
      if (match) {
        ids.add(Number(match[1]))
      }
    }
    return ids
  }, [rowSelectionState])

  const handleToggleTreeSelect = useCallback(
    (channelId: number, checked: boolean) => {
      table.setRowSelection((prev) => {
        const next = { ...prev }
        const rowKey = `channel:${channelId}`
        if (checked) {
          next[rowKey] = true
        } else {
          delete next[rowKey]
        }
        return next
      })
    },
    [table]
  )

  const handleToggleTreeSelectMany = useCallback(
    (channelIds: number[], checked: boolean) => {
      table.setRowSelection((prev) => {
        const next = { ...prev }
        for (const channelId of channelIds) {
          const rowKey = `channel:${channelId}`
          if (checked) {
            next[rowKey] = true
          } else {
            delete next[rowKey]
          }
        }
        return next
      })
    },
    [table]
  )

  const hasActiveTreeFilters = Boolean(
    shouldSearch ||
    groupFilter.some((v) => v && v !== 'all') ||
    statusFilter.some((v) => v && v !== 'all') ||
    typeFilter.some((v) => v && v !== 'all')
  )
  const treeAutoExpandKey = JSON.stringify([
    providerSearch.search.id,
    modelFilter,
    groupFilter,
    statusFilter,
    typeFilter,
    hasActiveTreeFilters ? pagination.pageIndex : 0,
  ])

  // Prepare filter options from existing channel types only.
  const typeFilterOptions = useMemo(() => {
    const counts = typeCounts || {}
    const typeIds = Object.entries(counts)
      .map(([type, count]) => ({
        type: Number(type),
        count: Number(count) || 0,
      }))
      .filter((item) => item.type > 0 && item.count > 0)
      .sort((a, b) => {
        const labelA = t(getChannelTypeLabel(a.type))
        const labelB = t(getChannelTypeLabel(b.type))
        return labelA.localeCompare(labelB)
      })

    const selectedType = typeFilter.find((value) => value !== 'all')
    if (selectedType) {
      const selectedTypeId = Number(selectedType)
      const alreadyIncluded = typeIds.some(
        (item) => item.type === selectedTypeId
      )
      if (selectedTypeId > 0 && !alreadyIncluded) {
        typeIds.push({
          type: selectedTypeId,
          count: Number(counts[selectedType]) || 0,
        })
      }
    }

    const totalTypes = Object.values(counts).reduce(
      (sum, count) => sum + (Number(count) || 0),
      0
    )

    return [
      {
        label: 'All Types',
        value: 'all',
        count: totalTypes,
      },
      ...typeIds.map((item) => ({
        label: getChannelTypeLabel(item.type),
        value: String(item.type),
        count: item.count,
        iconNode: <ChannelTypeLogo type={item.type} size={16} />,
      })),
    ]
  }, [t, typeCounts, typeFilter])

  const groupFilterOptions = [
    { label: t('All Groups'), value: 'all' },
    ...groupOptions.map((option) => ({
      ...option,
      label: sensitiveVisible ? option.label : '••••',
    })),
  ]

  const handleLayoutChange = (next: ProviderLayoutMode) => {
    setProviderLayout(next)
    if (pagination.pageIndex > 0) {
      onPaginationChange({ ...pagination, pageIndex: 0 })
    }
  }

  const layoutOptions: {
    value: ProviderLayoutMode
    label: string
    icon: typeof FolderTree
  }[] = [
    { value: 'tree', label: t('Supplier Tree'), icon: FolderTree },
    { value: 'card', label: t('Card view'), icon: LayoutGrid },
    { value: 'table', label: t('Table view'), icon: Table2 },
  ]

  const layoutSwitcher = (
    <div
      role='group'
      aria-label={t('View mode')}
      className='inline-flex items-center rounded-md border p-0.5'
    >
      {layoutOptions.map((opt) => {
        const Icon = opt.icon
        const active = providerLayout === opt.value
        return (
          <Tooltip key={opt.value}>
            <TooltipTrigger
              render={
                <Button
                  type='button'
                  variant={active ? 'secondary' : 'ghost'}
                  size='icon'
                  aria-label={opt.label}
                  aria-pressed={active}
                  onClick={() => handleLayoutChange(opt.value)}
                  className='size-7'
                />
              }
            >
              <Icon className='size-3.5' aria-hidden='true' />
            </TooltipTrigger>
            <TooltipContent>{opt.label}</TooltipContent>
          </Tooltip>
        )
      })}
    </div>
  )

  const toolbarNode = (
    <DataTableToolbar
      table={table}
      collapsibleOnMobile
      hideViewOptions={isTreeLayout}
      searchPlaceholder={t('Filter by name or ID...')}
      searchDebounceMs={500}
      onReset={() => {
        resetModelFilterInput()
      }}
      additionalSearch={
        <Input
          placeholder={t('Filter by model...')}
          value={modelFilterInput}
          onChange={onModelFilterInputChange}
          onCompositionStart={onModelFilterCompositionStart}
          onCompositionEnd={onModelFilterCompositionEnd}
          className='w-full sm:w-[150px] lg:w-[180px]'
        />
      }
      filters={[
        {
          columnId: 'status',
          title: t('Status'),
          options: [...CHANNEL_STATUS_OPTIONS],
          singleSelect: true,
        },
        {
          columnId: 'type',
          title: t('Type'),
          options: typeFilterOptions,
          singleSelect: true,
        },
        {
          columnId: 'group',
          title: t('Group'),
          options: groupFilterOptions,
          singleSelect: true,
          translateOptionLabels: false,
        },
      ]}
      preActions={
        <>
          <Tooltip>
            <TooltipTrigger
              render={
                <Button
                  variant='ghost'
                  size='icon'
                  onClick={() => setSensitiveVisible(!sensitiveVisible)}
                  aria-label={sensitiveVisible ? t('Hide') : t('Show')}
                  className='text-muted-foreground hover:text-foreground size-8'
                />
              }
            >
              {sensitiveVisible ? <Eye aria-hidden /> : <EyeOff aria-hidden />}
            </TooltipTrigger>
            <TooltipContent>
              {sensitiveVisible ? t('Hide') : t('Show')}
            </TooltipContent>
          </Tooltip>
          <Tooltip>
            <TooltipTrigger
              render={
                <Button
                  variant='ghost'
                  size='icon'
                  onClick={() => {
                    if (groupsQuery.isError) void groupsQuery.refetch()
                    void refetch()
                  }}
                  aria-label={t('Refresh')}
                  aria-busy={isFetching}
                  className='text-muted-foreground hover:text-foreground size-8'
                />
              }
            >
              <RefreshCw
                aria-hidden
                className={cn(isFetching && 'animate-spin')}
              />
            </TooltipTrigger>
            <TooltipContent>{t('Refresh')}</TooltipContent>
          </Tooltip>
          {layoutSwitcher}
        </>
      }
    />
  )

  const failedToLoad = data === null || (isError && !rawChannels.length)

  return (
    <ChannelPriorityContext.Provider value={dragControls}>
      {!readOnlySnapshot &&
        priorityActionContainer &&
        createPortal(
          <ChannelPriorityModeToggle
            active={reorderActive}
            viewMode={providerLayout === 'card' ? 'card' : 'table'}
            reason={dragReason}
            onChange={() => setReorderEnabled((value) => !value)}
          />,
          priorityActionContainer
        )}
      <ChannelPriorityDropHint
        container={drag.feedbackContainer}
        order={priorityOrder}
        channels={rawChannels}
      />
      <div className='flex h-full min-h-0 flex-col'>
        {isError && !failedToLoad && (
          <div
            role='alert'
            className='flex flex-wrap items-center gap-2 text-sm'
          >
            {t('Refresh failed. Showing the last successful snapshot.')}
            <Button
              size='sm'
              variant='outline'
              disabled={isFetching}
              onClick={() => void refetch()}
            >
              {t('Retry')}
            </Button>
          </div>
        )}
        <div
          ref={drag.root}
          role='region'
          aria-label={t('Channels')}
          {...drag.rootEvents}
          className='relative flex h-full min-h-0 flex-col gap-2.5 data-[priority-dragging=true]:select-none sm:gap-3 data-[priority-dragging=true]:[&_[data-sortable-id]]:pointer-events-none'
        >
          {toolbarNode}
          {failedToLoad && (
            <div className='min-h-0 flex-1 overflow-auto'>
              <ErrorState
                title={
                  data === null
                    ? t('You do not have permission to perform this action.')
                    : t('Failed to fetch channels. Please try again later')
                }
                onRetry={() => void refetch()}
              />
            </div>
          )}
          {!failedToLoad && isTreeLayout && (
            <>
              <div className='min-h-0 flex-1 overflow-auto pr-0.5'>
                <ProviderGroupTree
                  channels={rawChannels}
                  isLoading={isLoading}
                  isFetching={isFetching}
                  autoExpand={hasActiveTreeFilters}
                  autoExpandKey={treeAutoExpandKey}
                  selectedIds={selectedIds}
                  onToggleSelect={handleToggleTreeSelect}
                  onToggleSelectMany={handleToggleTreeSelectMany}
                  onModelClick={handleModelDrillDown}
                  batchMode={selectionEnabled}
                  readOnly={readOnlySnapshot}
                />
              </div>
              <PageFooterPortal>
                <DataTablePagination table={table} compact={isMobile} />
              </PageFooterPortal>
              {selectionEnabled ? <DataTableBulkActions table={table} /> : null}
            </>
          )}
          {!failedToLoad && !isTreeLayout && (
            <DataTablePage
              table={table}
              columns={columns}
              isLoading={isLoading}
              isFetching={isFetching}
              emptyTitle={t('No Channels Found')}
              emptyDescription={t(
                'No channels available. Create your first channel to get started.'
              )}
              skeletonKeyPrefix='channel-skeleton'
              toolbar={null}
              enableCardView
              viewMode={providerLayout === 'card' ? 'card' : 'table'}
              renderCard={(row, { isSelected }) => (
                <ChannelCard
                  row={row}
                  isSelected={isSelected}
                  reorderEnabled={reorderActive}
                  readOnly={readOnlySnapshot}
                  onModelClick={handleModelDrillDown}
                />
              )}
              cardGridClassName='grid grid-cols-1 gap-3 sm:gap-4 lg:grid-cols-3'
              applyHeaderSize
              afterTable={
                !readOnlySnapshot && (
                  <ChannelPriorityStatus order={priorityOrder} />
                )
              }
              getRowClassName={(row, { isMobile: rowIsMobile }) => {
                if (!isDisabledChannelRow(row.original)) {
                  return undefined
                }
                if (rowIsMobile) {
                  return DISABLED_ROW_MOBILE
                }
                return DISABLED_ROW_DESKTOP
              }}
              bulkActions={
                selectionEnabled ? <DataTableBulkActions table={table} /> : null
              }
            />
          )}
        </div>
      </div>
    </ChannelPriorityContext.Provider>
  )
}
