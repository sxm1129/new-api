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
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { getRouteApi } from '@tanstack/react-router'
import {
  AlertTriangle,
  ArrowRight,
  Pencil,
  Plus,
  Power,
  PowerOff,
  RefreshCw,
  Search,
  TestTube,
} from 'lucide-react'
import { useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { EmptyState } from '@/components/empty-state'
import { StatusBadge } from '@/components/status-badge'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { useDebounce } from '@/hooks/use-debounce'
import { toIntlLocale } from '@/i18n/languages'
import {
  ADMIN_PERMISSION_ACTIONS,
  ADMIN_PERMISSION_RESOURCES,
  hasPermission,
} from '@/lib/admin-permissions'
import { formatNumber } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'
import { getLobeIcon } from '@/lib/lobe-icon'
import { resolveModelProvider } from '@/lib/model-provider'
import {
  requireServerSuccess,
  translateServerText,
} from '@/lib/server-error-message'
import { cn } from '@/lib/utils'
import { useAuthStore } from '@/stores/auth-store'

import { getChannel, getChannelModelRouting, getGroups } from '../api'
import { CHANNEL_STATUS } from '../constants'
import {
  channelsQueryKeys,
  formatResponseTime,
  getChannelGroupFilterOptionLabel,
  handleTestChannel,
  handleToggleChannelStatus,
  invalidateChannelQueries,
  parseGroupsList,
} from '../lib'
import type {
  ModelRoutingChannel,
  ModelRoutingItem,
  ModelRoutingTierRole,
} from '../types'
import { ChannelCostBadge } from './channel-cost-badge'
import { ChannelGroupBadge } from './channel-group-badge'
import { ChannelProtocolTag } from './channel-type-badge'
import { useChannels } from './channels-provider'

const route = getRouteApi('/_authenticated/channels/')
const OTHER_VENDOR_KEY = '__other__'

function getTierRoleBadgeConfig(
  role: ModelRoutingTierRole,
  estimatedShare: number,
  locale: string | undefined,
  t: (key: string, options?: Record<string, unknown>) => string
): {
  label: string
  variant: 'success' | 'info' | 'blue' | 'neutral' | 'danger'
} {
  switch (role) {
    case 'primary':
      return { label: t('Primary'), variant: 'success' }
    case 'co_primary': {
      const pct = formatNumber(Math.round(estimatedShare * 100), locale)
      return {
        label: t('Co-Primary · {{percent}}%', { percent: pct }),
        variant: 'info',
      }
    }
    case 'backup':
      return { label: t('Backup'), variant: 'blue' }
    case 'fallback':
      return { label: t('Fallback'), variant: 'neutral' }
    case 'disabled':
    default:
      return { label: t('Disabled'), variant: 'danger' }
  }
}

function RoutingChannelNode(props: {
  modelName: string
  node: ModelRoutingChannel
  sensitiveVisible: boolean
  canWrite: boolean
  canOperate: boolean
  onEditChannel: (channelId: number) => void
}) {
  const { t, i18n } = useTranslation()
  const queryClient = useQueryClient()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const [busy, setBusy] = useState(false)
  const node = props.node
  const isEnabled = node.status === CHANNEL_STATUS.ENABLED
  const roleBadge = getTierRoleBadgeConfig(
    node.tier_role,
    node.estimated_share,
    locale,
    t
  )
  const groups = parseGroupsList(node.group)
  const rawSupplierTag = node.tag?.trim() ?? ''
  let supplierDisplay = t('Untagged')
  if (rawSupplierTag) {
    supplierDisplay = props.sensitiveVisible ? rawSupplierTag : '••••'
  }

  const handleToggle = async () => {
    setBusy(true)
    try {
      await handleToggleChannelStatus(node.id, node.status, queryClient)
    } finally {
      setBusy(false)
    }
  }

  const handleTest = async () => {
    setBusy(true)
    try {
      await handleTestChannel(
        node.id,
        { channelName: node.name, testModel: props.modelName },
        () => {
          void invalidateChannelQueries(queryClient)
        }
      )
    } finally {
      setBusy(false)
    }
  }

  return (
    <div
      className={cn(
        'bg-card flex max-w-full flex-col gap-1.5 rounded-lg border px-2.5 py-2 text-xs transition-colors',
        !isEnabled && 'bg-muted/35 opacity-70'
      )}
    >
      {/* Top line: role + supplier + channel name + quick actions */}
      <div className='flex items-center justify-between gap-2'>
        <div className='flex min-w-0 items-center gap-1.5'>
          <StatusBadge
            label={roleBadge.label}
            variant={roleBadge.variant}
            size='sm'
            copyable={false}
            showDot={false}
          />
          <Badge
            variant='outline'
            className='h-5 max-w-[110px] truncate px-1.5 text-[11px] font-medium'
          >
            {supplierDisplay}
          </Badge>
          <button
            type='button'
            onClick={() => props.onEditChannel(node.id)}
            disabled={!props.canWrite}
            className='hover:text-primary max-w-[180px] truncate text-left font-medium transition-colors disabled:cursor-default disabled:hover:text-current'
            title={props.sensitiveVisible ? node.name : '••••'}
          >
            {props.sensitiveVisible ? node.name : '••••'}
          </button>
        </div>

        <div className='flex shrink-0 items-center gap-0.5'>
          {props.canOperate && (
            <TooltipProvider delay={150}>
              <Tooltip>
                <TooltipTrigger
                  render={
                    <Button
                      type='button'
                      variant='ghost'
                      size='icon'
                      className='size-6'
                      disabled={busy}
                      onClick={() => void handleTest()}
                      aria-label={t('Test Model')}
                    />
                  }
                >
                  <TestTube className='size-3.5' aria-hidden='true' />
                </TooltipTrigger>
                <TooltipContent side='top'>
                  {t('Test {{model}} on this channel', {
                    model: props.modelName,
                  })}
                </TooltipContent>
              </Tooltip>
            </TooltipProvider>
          )}
          {props.canOperate && (
            <TooltipProvider delay={150}>
              <Tooltip>
                <TooltipTrigger
                  render={
                    <Button
                      type='button'
                      variant='ghost'
                      size='icon'
                      className='size-6'
                      disabled={busy}
                      onClick={() => void handleToggle()}
                      aria-label={isEnabled ? t('Disable') : t('Enable')}
                    />
                  }
                >
                  {isEnabled ? (
                    <PowerOff
                      className='text-muted-foreground size-3.5'
                      aria-hidden='true'
                    />
                  ) : (
                    <Power
                      className='text-success size-3.5'
                      aria-hidden='true'
                    />
                  )}
                </TooltipTrigger>
                <TooltipContent side='top'>
                  {isEnabled ? t('Disable') : t('Enable')}
                </TooltipContent>
              </Tooltip>
            </TooltipProvider>
          )}
          {props.canWrite && (
            <TooltipProvider delay={150}>
              <Tooltip>
                <TooltipTrigger
                  render={
                    <Button
                      type='button'
                      variant='ghost'
                      size='icon'
                      className='size-6'
                      onClick={() => props.onEditChannel(node.id)}
                      aria-label={t('Edit')}
                    />
                  }
                >
                  <Pencil className='size-3.5' aria-hidden='true' />
                </TooltipTrigger>
                <TooltipContent side='top'>{t('Edit Channel')}</TooltipContent>
              </Tooltip>
            </TooltipProvider>
          )}
        </div>
      </div>

      {/* Bottom line: cost, priority, protocol, response time, groups, upstream mapping */}
      <div className='flex flex-wrap items-center gap-1.5'>
        <ChannelCostBadge multiplier={node.cost_multiplier} />
        <Badge
          variant='secondary'
          className='h-5 px-1.5 font-mono text-[11px] font-normal tabular-nums'
        >
          P{node.priority}
        </Badge>
        <ChannelProtocolTag type={node.type} pluginKey={node.task_plugin_key} />
        {node.response_time > 0 && (
          <span className='text-muted-foreground font-mono text-[11px] tabular-nums'>
            {formatResponseTime(node.response_time, t)}
          </span>
        )}
        {groups.map((g) => (
          <ChannelGroupBadge
            key={g}
            group={g}
            sensitiveVisible={props.sensitiveVisible}
            size='sm'
          />
        ))}
      </div>

      {node.upstream_model && (
        <div className='text-muted-foreground flex items-center gap-1 font-mono text-[11px]'>
          <ArrowRight className='size-3 shrink-0' aria-hidden='true' />
          <span className='truncate' title={node.upstream_model}>
            {node.upstream_model}
          </span>
        </div>
      )}

      {!isEnabled && node.status_reason && (
        <TooltipProvider delay={150}>
          <Tooltip>
            <TooltipTrigger
              render={
                <div className='text-destructive flex items-center gap-1 text-[11px]' />
              }
            >
              <AlertTriangle className='size-3 shrink-0' aria-hidden='true' />
              <span className='max-w-[260px] truncate'>
                {translateServerText(t, node.status_reason)}
              </span>
            </TooltipTrigger>
            <TooltipContent side='bottom' className='max-w-xs'>
              <p className='text-xs wrap-anywhere'>
                {translateServerText(t, node.status_reason)}
              </p>
            </TooltipContent>
          </Tooltip>
        </TooltipProvider>
      )}
    </div>
  )
}

export function ModelRoutingView() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const search = route.useSearch()
  const navigate = route.useNavigate()
  const { sensitiveVisible, setCurrentRow, setOpen } = useChannels()
  const currentUser = useAuthStore((s) => s.auth.user)

  const canWrite = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.CHANNEL,
    ADMIN_PERMISSION_ACTIONS.WRITE
  )
  const canOperate = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.CHANNEL,
    ADMIN_PERMISSION_ACTIONS.OPERATE
  )

  const [keywordInput, setKeywordInput] = useState(search.filter ?? '')
  const [pendingKeyword, setPendingKeyword] = useState(search.filter ?? '')
  const isComposingRef = useRef(false)
  const debouncedKeyword = useDebounce(pendingKeyword, 250)
  const [groupFilter, setGroupFilter] = useState<string>(
    search.group?.[0] ?? 'all'
  )
  const [statusFilter, setStatusFilter] = useState<string>(
    search.status?.[0] ?? 'all'
  )
  const selectedVendor = search.vendor ?? ''
  const singlePointOnly = Boolean(search.singlePointOnly)

  const { data: groupsData } = useQuery({
    queryKey: ['groups'],
    queryFn: async () => requireServerSuccess(await getGroups()),
  })

  const queryParams = useMemo(
    () => ({
      keyword: debouncedKeyword.trim() || undefined,
      group: groupFilter !== 'all' ? groupFilter : undefined,
      status: statusFilter !== 'all' ? statusFilter : undefined,
      single_point_only: singlePointOnly || undefined,
    }),
    [debouncedKeyword, groupFilter, statusFilter, singlePointOnly]
  )

  const { data, isLoading, isFetching, refetch } = useQuery({
    queryKey: channelsQueryKeys.modelRouting(queryParams),
    queryFn: async () =>
      requireServerSuccess(await getChannelModelRouting(queryParams)),
    placeholderData: (prev) => prev,
  })

  const summary = data?.data?.summary
  const allItems = useMemo(() => data?.data?.items ?? [], [data])

  // Build vendor buckets from resolved model providers
  const vendorStats = useMemo(() => {
    const counts = new Map<
      string,
      { key: string; label: string; icon?: string; count: number }
    >()
    for (const item of allItems) {
      const provider = resolveModelProvider(item.model)
      const key = provider?.name ?? OTHER_VENDOR_KEY
      const label = provider?.label ?? provider?.name ?? t('Other')
      const existing = counts.get(key)
      if (existing) {
        existing.count++
      } else {
        counts.set(key, { key, label, icon: provider?.icon, count: 1 })
      }
    }
    return [...counts.values()].sort((a, b) => {
      if (a.key === OTHER_VENDOR_KEY) return 1
      if (b.key === OTHER_VENDOR_KEY) return -1
      return b.count - a.count || a.label.localeCompare(b.label)
    })
  }, [allItems, t])

  const filteredItems = useMemo(() => {
    if (!selectedVendor) {
      return allItems
    }
    return allItems.filter((item) => {
      const provider = resolveModelProvider(item.model)
      const key = provider?.name ?? OTHER_VENDOR_KEY
      return key === selectedVendor
    })
  }, [allItems, selectedVendor])

  const handleEditChannel = async (channelId: number) => {
    try {
      const res = requireServerSuccess(await getChannel(channelId))
      if (res.data) {
        setCurrentRow(res.data)
        setOpen('update-channel')
      }
    } catch (error) {
      handleServerError(error)
    }
  }

  const updateRouteFilters = (patch: {
    vendor?: string
    singlePointOnly?: boolean
  }) => {
    void navigate({
      search: (prev) => ({
        ...prev,
        ...patch,
      }),
      replace: true,
    })
  }

  const getModelHealthBadge = (enabledCount: number) => {
    if (enabledCount === 0) {
      return { label: t('Unavailable'), variant: 'danger' as const }
    }
    if (enabledCount === 1) {
      return { label: t('Single-Point'), variant: 'warning' as const }
    }
    return {
      label: t('{{count}} routes', { count: enabledCount }),
      variant: 'success' as const,
    }
  }

  let routingListContent: React.ReactNode
  if (isLoading) {
    routingListContent = (
      <div className='space-y-2.5'>
        {[1, 2, 3, 4].map((i) => (
          <div key={`routing-skeleton-${i}`} className='rounded-lg border p-3'>
            <Skeleton className='mb-2 h-5 w-48' />
            <div className='flex gap-2'>
              <Skeleton className='h-14 w-64 rounded-lg' />
              <Skeleton className='h-14 w-64 rounded-lg' />
            </div>
          </div>
        ))}
      </div>
    )
  } else if (filteredItems.length === 0) {
    routingListContent = (
      <div className='rounded-lg border p-6'>
        <EmptyState
          title={t('No matching models')}
          description={t(
            'Try adjusting your search keyword, vendor, or group filter.'
          )}
        />
      </div>
    )
  } else {
    routingListContent = (
      <div
        className={cn(
          'space-y-2.5 transition-opacity',
          isFetching && 'opacity-70'
        )}
      >
        {filteredItems.map((item: ModelRoutingItem) => {
          const provider = resolveModelProvider(item.model)
          const healthBadge = getModelHealthBadge(item.enabled_count)

          return (
            <section
              key={item.model}
              className='bg-card/60 rounded-lg border p-3'
            >
              {/* Model header */}
              <div className='mb-2.5 flex flex-wrap items-center justify-between gap-2'>
                <div className='flex min-w-0 flex-wrap items-center gap-2'>
                  {provider?.icon && (
                    <span className='inline-flex shrink-0' aria-hidden='true'>
                      {getLobeIcon(provider.icon, 18)}
                    </span>
                  )}
                  <span className='font-mono text-sm font-semibold break-all'>
                    {item.model}
                  </span>
                  <CopyButton
                    value={item.model}
                    size='icon'
                    className='size-6'
                    iconClassName='size-3'
                  />
                  <StatusBadge
                    label={healthBadge.label}
                    variant={healthBadge.variant}
                    size='sm'
                    copyable={false}
                  />
                  {item.min_cost_multiplier > 0 && (
                    <ChannelCostBadge multiplier={item.min_cost_multiplier} />
                  )}
                </div>
                <div className='flex flex-wrap items-center gap-1'>
                  {item.groups.map((g) => (
                    <ChannelGroupBadge
                      key={g}
                      group={g}
                      sensitiveVisible={sensitiveVisible}
                      size='sm'
                    />
                  ))}
                </div>
              </div>

              {/* Ordered routing chain */}
              <div className='flex flex-wrap items-center gap-2'>
                {item.channels.map((node, index) => {
                  const prev = index > 0 ? item.channels[index - 1] : null
                  const sameTierAsPrev =
                    prev != null &&
                    prev.tier_rank > 0 &&
                    prev.tier_rank === node.tier_rank

                  return (
                    <div
                      key={`${item.model}-${node.id}`}
                      className='flex items-center gap-2'
                    >
                      {index > 0 && (
                        <span
                          className='text-muted-foreground inline-flex shrink-0 items-center'
                          title={
                            sameTierAsPrev
                              ? t('Same priority tier (weighted split)')
                              : t('Failover to next priority tier')
                          }
                        >
                          {sameTierAsPrev ? (
                            <Plus className='size-3.5' aria-hidden='true' />
                          ) : (
                            <ArrowRight
                              className='size-3.5'
                              aria-hidden='true'
                            />
                          )}
                        </span>
                      )}
                      <RoutingChannelNode
                        modelName={item.model}
                        node={node}
                        sensitiveVisible={sensitiveVisible}
                        canWrite={canWrite}
                        canOperate={canOperate}
                        onEditChannel={(id) => void handleEditChannel(id)}
                      />
                    </div>
                  )
                })}
              </div>
            </section>
          )
        })}
      </div>
    )
  }

  const hasSelectedVendorInStats = vendorStats.some(
    (vendor) => vendor.key === selectedVendor
  )

  return (
    <div className='flex h-full min-h-0 flex-1 flex-col gap-3'>
      {/* Health summary strip */}
      <div className='flex flex-wrap items-center gap-2'>
        <Button
          type='button'
          variant={
            !singlePointOnly && statusFilter === 'all' ? 'secondary' : 'outline'
          }
          size='sm'
          className='h-8 gap-1.5 text-xs'
          onClick={() => {
            setStatusFilter('all')
            updateRouteFilters({ singlePointOnly: false })
          }}
        >
          <span>{t('Total Models')}</span>
          <Badge variant='outline' className='h-5 px-1.5 tabular-nums'>
            {formatNumber(summary?.total_models ?? 0, locale)}
          </Badge>
        </Button>

        <Button
          type='button'
          variant={
            !singlePointOnly && statusFilter === 'enabled'
              ? 'secondary'
              : 'outline'
          }
          size='sm'
          className='h-8 gap-1.5 text-xs'
          onClick={() => {
            setStatusFilter('enabled')
            updateRouteFilters({ singlePointOnly: false })
          }}
        >
          <span>{t('Available')}</span>
          <Badge
            variant='outline'
            className='text-success h-5 px-1.5 tabular-nums'
          >
            {formatNumber(summary?.active_models ?? 0, locale)}
          </Badge>
        </Button>

        <Button
          type='button'
          variant={singlePointOnly ? 'secondary' : 'outline'}
          size='sm'
          className='h-8 gap-1.5 text-xs'
          onClick={() => {
            const nextSinglePoint = !singlePointOnly
            if (nextSinglePoint && statusFilter === 'disabled') {
              setStatusFilter('all')
            }
            updateRouteFilters({ singlePointOnly: nextSinglePoint })
          }}
        >
          <AlertTriangle
            className='size-3.5 text-amber-500'
            aria-hidden='true'
          />
          <span>{t('Single-Point')}</span>
          <Badge variant='outline' className='h-5 px-1.5 tabular-nums'>
            {formatNumber(summary?.single_point_models ?? 0, locale)}
          </Badge>
        </Button>

        {((summary?.disabled_only_models ?? 0) > 0 ||
          statusFilter === 'disabled') && (
          <Button
            type='button'
            variant={
              !singlePointOnly && statusFilter === 'disabled'
                ? 'secondary'
                : 'outline'
            }
            size='sm'
            className='h-8 gap-1.5 text-xs'
            onClick={() => {
              setStatusFilter('disabled')
              updateRouteFilters({ singlePointOnly: false })
            }}
          >
            <span>{t('Unavailable')}</span>
            <Badge
              variant='outline'
              className='text-destructive h-5 px-1.5 tabular-nums'
            >
              {formatNumber(summary?.disabled_only_models ?? 0, locale)}
            </Badge>
          </Button>
        )}
      </div>

      {/* Filter toolbar */}
      <div className='flex flex-wrap items-center gap-2'>
        <div className='relative min-w-[220px] flex-1 sm:max-w-xs'>
          <Search
            className='text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2'
            aria-hidden='true'
          />
          <Input
            value={keywordInput}
            onChange={(e) => {
              const next = e.target.value
              setKeywordInput(next)
              if (!isComposingRef.current) {
                setPendingKeyword(next)
              }
            }}
            onCompositionStart={() => {
              isComposingRef.current = true
            }}
            onCompositionEnd={(e) => {
              isComposingRef.current = false
              const next = e.currentTarget.value
              setKeywordInput(next)
              setPendingKeyword(next)
            }}
            placeholder={t('Filter by model, supplier, or channel...')}
            className='h-8 pl-8 text-xs'
          />
        </div>

        <Select
          value={groupFilter}
          onValueChange={(value) => setGroupFilter(value ?? 'all')}
        >
          <SelectTrigger className='h-8 w-[170px] text-xs'>
            <SelectValue placeholder={t('All Groups')} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value='all'>{t('All Groups')}</SelectItem>
            {(groupsData?.data ?? []).map((g) => (
              <SelectItem key={g} value={g}>
                {sensitiveVisible
                  ? getChannelGroupFilterOptionLabel(g, t)
                  : '••••'}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>

        <Select
          value={statusFilter}
          onValueChange={(value) => {
            const nextStatus = value ?? 'all'
            setStatusFilter(nextStatus)
            if (nextStatus === 'disabled' && singlePointOnly) {
              updateRouteFilters({ singlePointOnly: false })
            }
          }}
        >
          <SelectTrigger className='h-8 w-[130px] text-xs'>
            <SelectValue placeholder={t('Status')} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value='all'>{t('All Status')}</SelectItem>
            <SelectItem value='enabled'>{t('Enabled')}</SelectItem>
            <SelectItem value='disabled'>{t('Disabled')}</SelectItem>
          </SelectContent>
        </Select>

        <Button
          type='button'
          variant='ghost'
          size='icon'
          className='size-8'
          onClick={() => void refetch()}
          aria-label={t('Refresh')}
          aria-busy={isFetching}
        >
          <RefreshCw
            className={cn('size-4', isFetching && 'animate-spin')}
            aria-hidden='true'
          />
        </Button>
      </div>

      {/* Model vendor horizontal pills */}
      {(vendorStats.length > 1 || Boolean(selectedVendor)) && (
        <div className='flex flex-wrap items-center gap-1.5'>
          <Button
            type='button'
            variant={!selectedVendor ? 'secondary' : 'outline'}
            size='sm'
            className='h-7 px-2.5 text-xs'
            onClick={() => updateRouteFilters({ vendor: '' })}
          >
            {t('All Vendors')} ({formatNumber(allItems.length, locale)})
          </Button>
          {vendorStats.map((vendor) => (
            <Button
              key={vendor.key}
              type='button'
              variant={selectedVendor === vendor.key ? 'secondary' : 'outline'}
              size='sm'
              className='h-7 gap-1.5 px-2.5 text-xs'
              onClick={() =>
                updateRouteFilters({
                  vendor: selectedVendor === vendor.key ? '' : vendor.key,
                })
              }
            >
              {vendor.icon && (
                <span className='inline-flex shrink-0' aria-hidden='true'>
                  {getLobeIcon(vendor.icon, 14)}
                </span>
              )}
              <span>{vendor.label}</span>
              <span className='text-muted-foreground tabular-nums'>
                {formatNumber(vendor.count, locale)}
              </span>
            </Button>
          ))}
          {selectedVendor && !hasSelectedVendorInStats && (
            <Button
              type='button'
              variant='secondary'
              size='sm'
              className='h-7 gap-1.5 px-2.5 text-xs'
              onClick={() => updateRouteFilters({ vendor: '' })}
            >
              <span>
                {selectedVendor === OTHER_VENDOR_KEY
                  ? t('Other')
                  : selectedVendor}
              </span>
              <span className='text-muted-foreground tabular-nums'>
                {formatNumber(0, locale)}
              </span>
            </Button>
          )}
        </div>
      )}

      {/* Model routing cards */}
      <div className='min-h-0 flex-1 overflow-auto pr-0.5'>
        {routingListContent}
      </div>
    </div>
  )
}
