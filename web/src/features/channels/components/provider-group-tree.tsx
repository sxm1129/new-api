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
import {
  AlertTriangle,
  ChevronDown,
  ChevronRight,
  ChevronsDownUp,
  ChevronsUpDown,
  SlidersHorizontal,
} from 'lucide-react'
import { useEffect, useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { EmptyState } from '@/components/empty-state'
import { StatusBadge } from '@/components/status-badge'
import { TruncatedText } from '@/components/truncated-text'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Skeleton } from '@/components/ui/skeleton'
import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { toIntlLocale } from '@/i18n/languages'
import { formatCurrencyFromUSD, formatQuotaWithCurrency } from '@/lib/currency'
import { formatNumber } from '@/lib/format'
import { translateServerText } from '@/lib/server-error-message'
import { cn, truncateText } from '@/lib/utils'

import { CHANNEL_STATUS, CHANNEL_STATUS_CONFIG } from '../constants'
import {
  formatResponseTime,
  getChannelCostMultiplier,
  getResponseTimeConfig,
  groupChannelsBySupplier,
  parseChannelSettings,
  parseGroupsList,
  parseModelsList,
  type SupplierGroupSummary,
} from '../lib'
import type { Channel } from '../types'
import { ChannelCostBadge, SupplierCostRangeBadge } from './channel-cost-badge'
import { ChannelGroupBadge } from './channel-group-badge'
import { ChannelModelsPreview } from './channel-models-preview'
import { ChannelRowActionsLayoutContext } from './channel-row-actions-context'
import { ChannelProtocolTag } from './channel-type-badge'
import {
  BalanceCell,
  PriorityCell,
  UpstreamUpdateTags,
  WeightCell,
} from './channels-columns'
import { useChannels } from './channels-provider'
import { DataTableRowActions } from './data-table-row-actions'
import { DataTableTagRowActions } from './data-table-tag-row-actions'

const SENSITIVE_MASK = '••••'

export interface ProviderGroupTreeProps {
  channels: Channel[]
  isLoading: boolean
  isFetching: boolean
  autoExpand: boolean
  selectedIds: Set<number>
  onToggleSelect: (channelId: number, checked: boolean) => void
  batchMode: boolean
}

function formatSupplierBalanceValue(
  amount: number,
  currency: string,
  locale?: string
): string {
  if (currency === 'USD') {
    return formatCurrencyFromUSD(amount, {
      digitsLarge: 2,
      digitsSmall: 4,
      abbreviate: false,
    })
  }
  return `${formatNumber(amount, locale)} ${currency}`
}

function extractAutoDisableReason(channel: Channel): string {
  if (channel.status !== CHANNEL_STATUS.AUTO_DISABLED || !channel.other_info) {
    return ''
  }
  try {
    const parsed = JSON.parse(channel.other_info) as {
      status_reason?: string
    }
    return parsed.status_reason?.trim() ?? ''
  } catch {
    return ''
  }
}

function SupplierBalanceSummaryBadge(props: {
  summary: SupplierGroupSummary
  sensitiveVisible: boolean
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const balanceSummary = props.summary.balanceSummary

  if (balanceSummary.mode === 'none') {
    return null
  }

  let label: string
  if (!props.sensitiveVisible) {
    label = `${t('Remaining:')} ${SENSITIVE_MASK}`
  } else if (
    balanceSummary.mode === 'single_currency' &&
    balanceSummary.currency &&
    balanceSummary.totalAmount !== undefined
  ) {
    label = `${t('Remaining:')} ${formatSupplierBalanceValue(balanceSummary.totalAmount, balanceSummary.currency, locale)}`
  } else {
    label = t('{{count}} billing accounts', {
      count: balanceSummary.accounts.length,
    })
  }

  return (
    <TooltipProvider delay={200}>
      <Tooltip>
        <TooltipTrigger render={<span className='inline-flex shrink-0' />}>
          <StatusBadge
            label={label}
            variant='neutral'
            size='sm'
            copyable={false}
            showDot={false}
            className='cursor-help'
          />
        </TooltipTrigger>
        <TooltipContent side='top' className='max-w-xs'>
          {props.sensitiveVisible ? (
            <div className='space-y-1 text-xs'>
              {balanceSummary.accounts.map((acc) => (
                <div
                  key={acc.channelId}
                  className='flex items-center justify-between gap-3'
                >
                  <span className='truncate'>{acc.channelName}</span>
                  <span className='shrink-0 font-mono tabular-nums'>
                    {acc.unlimited
                      ? t('Unlimited')
                      : formatSupplierBalanceValue(
                          acc.amount,
                          acc.currency,
                          locale
                        )}
                  </span>
                </div>
              ))}
            </div>
          ) : (
            <span className='text-xs'>{SENSITIVE_MASK}</span>
          )}
        </TooltipContent>
      </Tooltip>
    </TooltipProvider>
  )
}

function SupplierChannelRow(props: {
  channel: Channel
  batchMode: boolean
  isSelected: boolean
  onToggleSelect: (channelId: number, checked: boolean) => void
  sensitiveVisible: boolean
}) {
  const { t } = useTranslation()
  const channel = props.channel
  const settings = parseChannelSettings(channel.setting)
  const isPassThrough = settings.pass_through_body_enabled === true
  const hasParamOverride = Boolean(channel.param_override?.trim())
  const models = parseModelsList(channel.models)
  const groups = parseGroupsList(channel.group)
  const costMultiplier = getChannelCostMultiplier(channel)
  const responseConfig = getResponseTimeConfig(channel.response_time)
  const isDisabled = channel.status !== CHANNEL_STATUS.ENABLED
  const statusConfig =
    CHANNEL_STATUS_CONFIG[
      channel.status as keyof typeof CHANNEL_STATUS_CONFIG
    ] || CHANNEL_STATUS_CONFIG[0]
  const autoDisableReason = extractAutoDisableReason(channel)

  return (
    <ChannelRowActionsLayoutContext.Provider value='table'>
      <div
        data-state={props.isSelected ? 'selected' : undefined}
        className={cn(
          'border-border/60 hover:bg-muted/35 flex flex-col gap-2.5 border-t px-3 py-2.5 transition-colors sm:px-4',
          isDisabled && 'bg-muted/20 opacity-75',
          props.isSelected && 'bg-primary/5'
        )}
      >
        <div className='flex flex-wrap items-start justify-between gap-2 lg:flex-nowrap lg:items-center'>
          {/* Left: selection + ID + name + protocol + cost + status */}
          <div className='flex min-w-0 flex-1 items-start gap-2.5'>
            {props.batchMode && (
              <Checkbox
                checked={props.isSelected}
                onCheckedChange={(checked) =>
                  props.onToggleSelect(channel.id, Boolean(checked))
                }
                aria-label={t('Select row')}
                className='mt-0.5 shrink-0'
              />
            )}
            <div className='min-w-0 flex-1 space-y-1.5'>
              <div className='flex flex-wrap items-center gap-1.5'>
                <span className='text-muted-foreground font-mono text-xs tabular-nums'>
                  #{props.sensitiveVisible ? channel.id : SENSITIVE_MASK}
                </span>
                <TruncatedText
                  text={props.sensitiveVisible ? channel.name : SENSITIVE_MASK}
                  className='text-sm font-medium'
                  maxWidth='max-w-[260px]'
                />
                <ChannelCostBadge multiplier={costMultiplier} />
                <ChannelProtocolTag
                  type={channel.type}
                  pluginKey={settings.task_plugin_key}
                />
                {isDisabled && (
                  <TooltipProvider delay={150}>
                    <Tooltip>
                      <TooltipTrigger render={<span className='inline-flex' />}>
                        <StatusBadge
                          label={t(statusConfig.label)}
                          variant={statusConfig.variant}
                          size='sm'
                          copyable={false}
                        />
                      </TooltipTrigger>
                      {autoDisableReason && (
                        <TooltipContent side='top' className='max-w-xs'>
                          <p className='text-xs wrap-anywhere'>
                            {translateServerText(t, autoDisableReason)}
                          </p>
                        </TooltipContent>
                      )}
                    </Tooltip>
                  </TooltipProvider>
                )}
                {isPassThrough && (
                  <TooltipProvider delay={100}>
                    <Tooltip>
                      <TooltipTrigger
                        render={
                          <AlertTriangle className='h-3.5 w-3.5 shrink-0 text-amber-500' />
                        }
                      />
                      <TooltipContent side='top'>
                        {t(
                          'Request body pass-through is enabled. The request body will be sent directly to the upstream without any conversion.'
                        )}
                      </TooltipContent>
                    </Tooltip>
                  </TooltipProvider>
                )}
                {hasParamOverride && (
                  <TooltipProvider delay={100}>
                    <Tooltip>
                      <TooltipTrigger
                        render={
                          <SlidersHorizontal className='text-info h-3.5 w-3.5 shrink-0' />
                        }
                      />
                      <TooltipContent side='top'>
                        {t('Override request parameters')}
                      </TooltipContent>
                    </Tooltip>
                  </TooltipProvider>
                )}
                <UpstreamUpdateTags channel={channel} />
              </div>

              {/* Models preview + friendly visibility groups + remark */}
              <div className='flex flex-wrap items-center gap-x-3 gap-y-1.5'>
                <ChannelModelsPreview
                  models={models}
                  modelMapping={channel.model_mapping}
                  maxVisible={3}
                />
                {groups.length > 0 && (
                  <div className='flex flex-wrap items-center gap-1'>
                    {groups.map((g) => (
                      <ChannelGroupBadge
                        key={g}
                        group={g}
                        sensitiveVisible={props.sensitiveVisible}
                        size='sm'
                      />
                    ))}
                  </div>
                )}
                {channel.remark &&
                  (props.sensitiveVisible ? (
                    <TooltipProvider delay={200}>
                      <Tooltip>
                        <TooltipTrigger
                          render={
                            <span className='text-muted-foreground text-xs' />
                          }
                        >
                          {truncateText(channel.remark, 36)}
                        </TooltipTrigger>
                        <TooltipContent side='bottom' className='max-w-xs'>
                          {channel.remark}
                        </TooltipContent>
                      </Tooltip>
                    </TooltipProvider>
                  ) : (
                    <span className='text-muted-foreground text-xs'>
                      {SENSITIVE_MASK}
                    </span>
                  ))}
              </div>
            </div>
          </div>

          {/* Right: Priority, Weight, Balance, Response Time, Row Actions */}
          <div className='flex flex-wrap items-center gap-2.5 lg:shrink-0'>
            <div className='flex items-center gap-1'>
              <span className='text-muted-foreground text-[11px]'>
                {t('Priority')}
              </span>
              <PriorityCell channel={channel} />
            </div>
            <div className='flex items-center gap-1'>
              <span className='text-muted-foreground text-[11px]'>
                {t('Weight')}
              </span>
              <WeightCell channel={channel} />
            </div>
            <div className='min-w-[120px]'>
              <BalanceCell channel={channel} />
            </div>
            <StatusBadge
              label={formatResponseTime(channel.response_time, t)}
              variant={responseConfig.variant}
              size='sm'
              copyable={false}
              showDot={false}
            />
            <DataTableRowActions row={{ original: channel }} />
          </div>
        </div>
      </div>
    </ChannelRowActionsLayoutContext.Provider>
  )
}

export function ProviderGroupTree(props: ProviderGroupTreeProps) {
  const { t, i18n } = useTranslation()
  const { sensitiveVisible } = useChannels()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)

  const groups = useMemo(
    () => groupChannelsBySupplier(props.channels),
    [props.channels]
  )

  const [expandedKeys, setExpandedKeys] = useState<Set<string>>(() => new Set())

  useEffect(() => {
    if (props.autoExpand) {
      setExpandedKeys(new Set(groups.map((g) => g.tag || '__untagged__')))
    }
  }, [props.autoExpand, groups])

  const allKeys = useMemo(
    () => groups.map((g) => g.tag || '__untagged__'),
    [groups]
  )
  const allExpanded =
    allKeys.length > 0 && allKeys.every((key) => expandedKeys.has(key))

  const toggleGroup = (key: string) => {
    setExpandedKeys((prev) => {
      const next = new Set(prev)
      if (next.has(key)) {
        next.delete(key)
      } else {
        next.add(key)
      }
      return next
    })
  }

  const handleToggleAll = () => {
    if (allExpanded) {
      setExpandedKeys(new Set())
    } else {
      setExpandedKeys(new Set(allKeys))
    }
  }

  if (props.isLoading) {
    return (
      <div className='space-y-2'>
        {[1, 2, 3, 4, 5].map((i) => (
          <div
            key={`supplier-skeleton-${i}`}
            className='rounded-lg border px-4 py-3'
          >
            <div className='flex items-center justify-between gap-3'>
              <div className='flex items-center gap-2'>
                <Skeleton className='h-4 w-4' />
                <Skeleton className='h-5 w-28' />
                <Skeleton className='h-5 w-20 rounded-full' />
              </div>
              <Skeleton className='h-5 w-32' />
            </div>
          </div>
        ))}
      </div>
    )
  }

  if (groups.length === 0) {
    return (
      <div className='rounded-lg border p-6'>
        <EmptyState
          title={t('No Channels Found')}
          description={t(
            'No channels available. Create your first channel to get started.'
          )}
        />
      </div>
    )
  }

  return (
    <div
      className={cn(
        'space-y-2 transition-opacity',
        props.isFetching && 'opacity-70'
      )}
    >
      {/* Tree overview bar with expand/collapse all */}
      <div className='flex flex-wrap items-center justify-between gap-2 px-1'>
        <span className='text-muted-foreground text-xs'>
          {t('{{suppliers}} suppliers · {{channels}} channels on this page', {
            suppliers: formatNumber(groups.length, locale),
            channels: formatNumber(props.channels.length, locale),
          })}
        </span>
        <Button
          type='button'
          variant='ghost'
          size='sm'
          onClick={handleToggleAll}
          className='text-muted-foreground hover:text-foreground h-7 gap-1.5 px-2 text-xs'
        >
          {allExpanded ? (
            <>
              <ChevronsDownUp className='size-3.5' aria-hidden='true' />
              {t('Collapse All')}
            </>
          ) : (
            <>
              <ChevronsUpDown className='size-3.5' aria-hidden='true' />
              {t('Expand All')}
            </>
          )}
        </Button>
      </div>

      {/* Supplier accordion list */}
      <div className='space-y-2'>
        {groups.map((summary) => {
          const groupKey = summary.tag || '__untagged__'
          const isExpanded = expandedKeys.has(groupKey)
          const usedDisplay = sensitiveVisible
            ? formatQuotaWithCurrency(summary.totalUsedQuota, {
                compact: true,
                locale,
              })
            : SENSITIVE_MASK

          let supplierDisplayName: string
          if (summary.isUntagged) {
            supplierDisplayName = t('Untagged Channels')
          } else if (sensitiveVisible) {
            supplierDisplayName = summary.tag
          } else {
            supplierDisplayName = SENSITIVE_MASK
          }

          return (
            <section
              key={groupKey}
              className='bg-card overflow-hidden rounded-lg border'
            >
              {/* Level-1 Supplier Header */}
              <div className='hover:bg-muted/40 flex flex-wrap items-center justify-between gap-x-4 gap-y-2 px-3 py-2.5 transition-colors sm:px-4'>
                <button
                  type='button'
                  aria-expanded={isExpanded}
                  onClick={() => toggleGroup(groupKey)}
                  className='focus-visible:ring-ring flex min-w-0 flex-1 cursor-pointer flex-wrap items-center gap-x-3 gap-y-1.5 rounded-sm text-left outline-none focus-visible:ring-2'
                >
                  {/* Left: chevron + supplier name + enabled ratio + auto-disable alert */}
                  <span className='flex min-w-0 flex-wrap items-center gap-2'>
                    <span className='text-muted-foreground inline-flex size-5 shrink-0 items-center justify-center'>
                      {isExpanded ? (
                        <ChevronDown className='size-4' aria-hidden='true' />
                      ) : (
                        <ChevronRight className='size-4' aria-hidden='true' />
                      )}
                    </span>
                    <span className='text-sm font-semibold'>
                      {supplierDisplayName}
                    </span>
                    <StatusBadge
                      label={t('{{enabled}}/{{total}} active', {
                        enabled: summary.enabledCount,
                        total: summary.totalCount,
                      })}
                      variant={summary.enabledCount > 0 ? 'success' : 'neutral'}
                      size='sm'
                      copyable={false}
                    />
                    {summary.autoDisabledCount > 0 && (
                      <Badge
                        variant='destructive'
                        className='h-5 gap-1 px-1.5 text-[11px] font-medium'
                      >
                        <AlertTriangle className='size-3' aria-hidden='true' />
                        {t('{{count}} auto-disabled', {
                          count: summary.autoDisabledCount,
                        })}
                      </Badge>
                    )}
                  </span>

                  {/* Cost range + visibility groups (non-interactive summary badges) */}
                  <span className='flex flex-wrap items-center gap-1.5'>
                    <SupplierCostRangeBadge
                      minCost={summary.minCost}
                      maxCost={summary.maxCost}
                    />
                    {summary.uniqueGroups.map((g) => (
                      <ChannelGroupBadge
                        key={g}
                        group={g}
                        sensitiveVisible={sensitiveVisible}
                        size='sm'
                      />
                    ))}
                  </span>
                </button>

                {/* Interactive sibling controls & metrics outside the accordion button */}
                <div className='flex flex-wrap items-center gap-2'>
                  <ChannelModelsPreview
                    models={summary.uniqueModels}
                    summaryOnly
                  />
                  <StatusBadge
                    label={`${t('Used:')} ${usedDisplay}`}
                    variant='neutral'
                    size='sm'
                    copyable={false}
                    showDot={false}
                  />
                  <SupplierBalanceSummaryBadge
                    summary={summary}
                    sensitiveVisible={sensitiveVisible}
                  />
                  {!summary.isUntagged && summary.channels[0] && (
                    <DataTableTagRowActions
                      row={{
                        original: {
                          ...summary.channels[0],
                          tag: summary.tag,
                        },
                      }}
                    />
                  )}
                </div>
              </div>

              {/* Level-2 Channel Tier Rows */}
              {isExpanded && (
                <div className='bg-background/50'>
                  {summary.channels.map((ch) => (
                    <SupplierChannelRow
                      key={ch.id}
                      channel={ch}
                      batchMode={props.batchMode}
                      isSelected={props.selectedIds.has(ch.id)}
                      onToggleSelect={props.onToggleSelect}
                      sensitiveVisible={sensitiveVisible}
                    />
                  ))}
                </div>
              )}
            </section>
          )
        })}
      </div>
    </div>
  )
}
