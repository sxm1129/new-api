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
  Eye,
  EyeOff,
  Loader2,
  Pencil,
  Play,
  Plus,
  Power,
  PowerOff,
  RefreshCw,
  Search,
  TestTube,
  X,
} from 'lucide-react'
import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { StatusBadge } from '@/components/status-badge'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from '@/components/ui/popover'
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

import { getChannel, getChannelModelRouting } from '../api'
import {
  CHANNEL_STATUS,
  ROUTING_LIMITS,
  isManualRoutingValue,
} from '../constants'
import { useChannelTestable } from '../hooks/use-task-plugin-option'
import {
  channelsQueryKeys,
  channelGroupOptions,
  channelSnapshotMeta,
  channelFieldWriter,
  formatResponseTime,
  getChannelGroupFilterOptionLabel,
  getChannelTypeLabel,
  handleTestChannel,
  handleToggleChannelStatus,
  handleUpdateChannelField,
  invalidateChannelQueries,
  observeChannelAccess,
  parseGroupsList,
} from '../lib'
import type {
  GetChannelResponse,
  GetModelRoutingResponse,
  ModelRoutingChannel,
  ModelRoutingItem,
  ModelRoutingStrategy,
  ModelRoutingTierRole,
} from '../types'
import { ChannelCostBadge } from './channel-cost-badge'
import { ChannelGroupBadge } from './channel-group-badge'
import { ChannelProtocolTag, ChannelTypeLogo } from './channel-type-badge'
import {
  readStoredChannelStatusFilter,
  syncChannelStatusFilterStorage,
} from './channels-columns'
import { useChannels, usePrivateChannelSearch } from './channels-provider'
import { RoutingSimulateDialog } from './dialogs/routing-simulate-dialog'

const route = getRouteApi('/_authenticated/channels/')
const OTHER_VENDOR_KEY = '__other__'
const SENSITIVE_MASK = '••••'

type ChannelBusyAction = 'toggle' | 'test' | 'priority' | 'weight'

function collectPoolGroups(channels: ModelRoutingChannel[]): string[] {
  const unique = new Set<string>()
  for (const channel of channels) {
    for (const group of parseGroupsList(channel.group)) {
      unique.add(group)
    }
  }
  return [...unique].sort((a, b) => {
    if (a === 'default') return -1
    if (b === 'default') return 1
    return a.localeCompare(b)
  })
}

function resolvePoolGroups(
  poolGroup: string | undefined,
  channels: ModelRoutingChannel[]
): string[] {
  const explicit = poolGroup ? parseGroupsList(poolGroup) : []
  if (explicit.length > 0) {
    return explicit
  }
  return collectPoolGroups(channels)
}

function getStrategyBadgeInfo(
  strategy: ModelRoutingStrategy | undefined,
  t: (key: string) => string
): { label: string; description?: string } | null {
  const normalized = strategy?.trim()
  if (!normalized) {
    return null
  }
  switch (normalized) {
    case 'cost_first':
      return {
        label: t('Cost First'),
        description: t(
          'Prefers lower-cost healthy channels within the active priority tier.'
        ),
      }
    case 'weighted_random':
      return {
        label: t('Weighted Random'),
        description: t(
          'Distributes traffic by channel weight within the active priority tier.'
        ),
      }
    case 'adaptive_ewma':
      return {
        label: t('Adaptive EWMA'),
        description: t(
          'Balances channel weight with live EWMA latency and success rate.'
        ),
      }
    case 'latency_p2c':
      return {
        label: t('Latency P2C'),
        description: t(
          'Samples two candidate channels and routes to the faster, healthier one.'
        ),
      }
    default:
      return { label: normalized }
  }
}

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
  isEditing: boolean
  busyAction: ChannelBusyAction | null
  onRunAction: (
    channelId: number,
    action: ChannelBusyAction,
    task: () => Promise<void>
  ) => Promise<void>
  onEditChannel: (channelId: number) => void
  onSupplierClick: (supplierTag: string) => void
}) {
  const { t, i18n } = useTranslation()
  const queryClient = useQueryClient()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const priorityInputId = useId()
  const weightInputId = useId()
  const [priorityOpen, setPriorityOpen] = useState(false)
  const [priorityDraft, setPriorityDraft] = useState('')
  const [weightOpen, setWeightOpen] = useState(false)
  const [weightDraft, setWeightDraft] = useState('')
  const busyAction = props.busyAction
  const prioritySaving = busyAction === 'priority'
  const weightSaving = busyAction === 'weight'
  const busy = busyAction !== null || props.isEditing
  const node = props.node
  const writePriority = channelFieldWriter(queryClient, node.id, 'priority')
  const writeWeight = channelFieldWriter(queryClient, node.id, 'weight')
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
    supplierDisplay = props.sensitiveVisible ? rawSupplierTag : SENSITIVE_MASK
  }
  const canDrillDownSupplier = Boolean(rawSupplierTag) && props.sensitiveVisible

  const trimmedPriorityDraft = priorityDraft.trim()
  const parsedPriority = Number(trimmedPriorityDraft)
  const isPriorityDraftValid =
    trimmedPriorityDraft !== '' &&
    isManualRoutingValue('priority', parsedPriority)

  const trimmedWeightDraft = weightDraft.trim()
  const parsedWeight = Number(trimmedWeightDraft)
  const isWeightDraftValid =
    trimmedWeightDraft !== '' && isManualRoutingValue('weight', parsedWeight)

  const handleSavePriority = async () => {
    if (!isPriorityDraftValid || busy) {
      return
    }
    if (parsedPriority === (writePriority.pending()?.value ?? node.priority)) {
      setPriorityOpen(false)
      return
    }
    await props.onRunAction(node.id, 'priority', async () => {
      const saved = await writePriority(parsedPriority, () =>
        handleUpdateChannelField(
          node.id,
          'priority',
          parsedPriority,
          queryClient
        )
      )
      if (saved) setPriorityOpen(false)
    })
  }

  const handleSaveWeight = async () => {
    if (!isWeightDraftValid || busy) {
      return
    }
    if (
      parsedWeight ===
      (writeWeight.pending()?.value ??
        (node.weight_defaulted ? undefined : node.weight))
    ) {
      setWeightOpen(false)
      return
    }
    await props.onRunAction(node.id, 'weight', async () => {
      const saved = await writeWeight(parsedWeight, () =>
        handleUpdateChannelField(node.id, 'weight', parsedWeight, queryClient)
      )
      if (saved) setWeightOpen(false)
    })
  }

  const handleToggle = async () => {
    await props.onRunAction(node.id, 'toggle', async () => {
      await handleToggleChannelStatus(node.id, node.status, queryClient)
    })
  }

  const testable = useChannelTestable(
    {
      type: node.type,
      task_plugin_key: node.task_plugin_key,
      plugin_routes: node.plugin_routes,
    },
    {
      model: props.modelName,
      upstreamModel: node.upstream_model,
    }
  )

  const handleTest = async () => {
    if (!testable) return
    await props.onRunAction(node.id, 'test', async () => {
      await handleTestChannel(
        node.id,
        {
          channelName: props.sensitiveVisible ? node.name : SENSITIVE_MASK,
          testModel: props.modelName,
        },
        () => {
          void invalidateChannelQueries(queryClient)
        }
      )
    })
  }

  let toggleIcon = (
    <Power className='text-success size-3.5' aria-hidden='true' />
  )
  if (busyAction === 'toggle') {
    toggleIcon = (
      <Loader2 className='h-3.5 w-3.5 animate-spin' aria-hidden='true' />
    )
  } else if (isEnabled) {
    toggleIcon = (
      <PowerOff className='text-muted-foreground size-3.5' aria-hidden='true' />
    )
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
            label={
              isEnabled && groups.length === 0
                ? t('Check configuration')
                : roleBadge.label
            }
            variant={
              isEnabled && groups.length === 0 ? 'warning' : roleBadge.variant
            }
            size='sm'
            copyable={false}
            showDot={false}
          />
          {canDrillDownSupplier ? (
            <Badge
              variant='outline'
              render={
                <button
                  type='button'
                  onClick={() => props.onSupplierClick(rawSupplierTag)}
                />
              }
              className='hover:border-primary/50 hover:text-primary h-5 max-w-[110px] cursor-pointer px-1.5 text-[11px] font-medium transition-colors'
              title={supplierDisplay}
            >
              <span className='truncate'>{supplierDisplay}</span>
            </Badge>
          ) : (
            <Badge
              variant='outline'
              className='h-5 max-w-[110px] px-1.5 text-[11px] font-medium'
              title={supplierDisplay}
            >
              <span className='truncate'>{supplierDisplay}</span>
            </Badge>
          )}
          <button
            type='button'
            onClick={() => props.onEditChannel(node.id)}
            disabled={!props.canWrite || props.isEditing}
            aria-busy={props.isEditing || undefined}
            className='hover:text-primary focus-visible:ring-ring max-w-[180px] truncate rounded-sm text-left font-medium transition-colors outline-none focus-visible:ring-2 disabled:cursor-default disabled:hover:text-current'
            title={props.sensitiveVisible ? node.name : SENSITIVE_MASK}
          >
            {props.sensitiveVisible ? node.name : SENSITIVE_MASK}
          </button>
        </div>

        <div className='flex shrink-0 items-center gap-0.5'>
          {props.canOperate && (
            <Tooltip>
              <TooltipTrigger
                render={<span className='inline-flex shrink-0' />}
              >
                <Button
                  type='button'
                  variant='ghost'
                  size='icon'
                  className='size-6'
                  disabled={busy || !testable}
                  aria-busy={busyAction === 'test'}
                  onClick={() => void handleTest()}
                  aria-label={t('Test Model')}
                >
                  {busyAction === 'test' ? (
                    <Loader2
                      className='h-3.5 w-3.5 animate-spin'
                      aria-hidden='true'
                    />
                  ) : (
                    <TestTube className='size-3.5' aria-hidden='true' />
                  )}
                </Button>
              </TooltipTrigger>
              <TooltipContent side='top'>
                {testable
                  ? t('Test {{model}} on this channel', {
                      model: props.modelName,
                    })
                  : t('This channel does not support connection testing')}
              </TooltipContent>
            </Tooltip>
          )}
          {props.canOperate && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Button
                    type='button'
                    variant='ghost'
                    size='icon'
                    className='size-6'
                    disabled={busy}
                    aria-busy={busyAction === 'toggle'}
                    onClick={() => void handleToggle()}
                    aria-label={isEnabled ? t('Disable') : t('Enable')}
                  />
                }
              >
                {toggleIcon}
              </TooltipTrigger>
              <TooltipContent side='top'>
                {isEnabled ? t('Disable') : t('Enable')}
              </TooltipContent>
            </Tooltip>
          )}
          {props.canWrite && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Button
                    type='button'
                    variant='ghost'
                    size='icon'
                    className='size-6'
                    disabled={busy}
                    aria-busy={props.isEditing}
                    onClick={() => props.onEditChannel(node.id)}
                    aria-label={t('Edit')}
                  />
                }
              >
                {props.isEditing ? (
                  <Loader2
                    className='h-3.5 w-3.5 animate-spin'
                    aria-hidden='true'
                  />
                ) : (
                  <Pencil className='size-3.5' aria-hidden='true' />
                )}
              </TooltipTrigger>
              <TooltipContent side='top'>{t('Edit Channel')}</TooltipContent>
            </Tooltip>
          )}
        </div>
      </div>

      {/* Bottom line: cost, priority, weight, protocol, response time, groups, upstream mapping */}
      <div className='flex flex-wrap items-center gap-1.5'>
        <ChannelCostBadge multiplier={node.cost_multiplier} />
        {props.canWrite ? (
          <Popover
            open={priorityOpen}
            onOpenChange={(nextOpen) => {
              setPriorityOpen(nextOpen)
              if (nextOpen) {
                setPriorityDraft(
                  String(writePriority.pending()?.value ?? node.priority)
                )
              }
            }}
          >
            <PopoverTrigger
              render={
                <Badge
                  variant='secondary'
                  render={
                    <button
                      type='button'
                      disabled={busy || prioritySaving}
                      aria-label={t('Edit priority (current: {{priority}})', {
                        priority: node.priority,
                      })}
                    />
                  }
                  className='hover:border-primary/50 hover:text-primary h-5 cursor-pointer border border-transparent px-1.5 font-mono text-[11px] font-normal tabular-nums transition-colors'
                  title={t('Edit priority (current: {{priority}})', {
                    priority: node.priority,
                  })}
                />
              }
            >
              P{formatNumber(node.priority, locale)}
            </PopoverTrigger>
            <PopoverContent align='start' className='w-auto p-2.5'>
              <form
                onSubmit={(e) => {
                  e.preventDefault()
                  void handleSavePriority()
                }}
                className='flex flex-col gap-2'
              >
                <Label
                  htmlFor={priorityInputId}
                  className='text-xs font-medium'
                >
                  {t('Priority')}
                </Label>
                <div className='flex items-center gap-1.5'>
                  <Input
                    id={priorityInputId}
                    type='number'
                    min={ROUTING_LIMITS.priority.min}
                    max={ROUTING_LIMITS.priority.max}
                    step={1}
                    value={priorityDraft}
                    onChange={(e) => setPriorityDraft(e.target.value)}
                    disabled={busy}
                    className='h-7 w-24 font-mono text-xs tabular-nums'
                    autoFocus
                  />
                  <Button
                    type='submit'
                    size='sm'
                    className='h-7 px-2.5 text-xs'
                    disabled={busy || !isPriorityDraftValid}
                  >
                    {prioritySaving ? (
                      <Loader2
                        className='size-3.5 animate-spin'
                        aria-hidden='true'
                      />
                    ) : (
                      t('Save')
                    )}
                  </Button>
                </div>
                <p className='text-muted-foreground max-w-56 text-xs'>
                  {t(ROUTING_LIMITS.priority.message)}{' '}
                  {!isManualRoutingValue('priority', node.priority) &&
                    t(
                      'Legacy or sort-generated priority. Leave unchanged to preserve it.'
                    )}
                </p>
              </form>
            </PopoverContent>
          </Popover>
        ) : (
          <Badge
            variant='secondary'
            className='h-5 px-1.5 font-mono text-[11px] font-normal tabular-nums'
          >
            P{formatNumber(node.priority, locale)}
          </Badge>
        )}
        {props.canWrite ? (
          <Popover
            open={weightOpen}
            onOpenChange={(nextOpen) => {
              setWeightOpen(nextOpen)
              if (nextOpen) {
                setWeightDraft(
                  String(writeWeight.pending()?.value ?? node.weight)
                )
              }
            }}
          >
            <PopoverTrigger
              render={
                <Badge
                  variant='outline'
                  render={
                    <button
                      type='button'
                      disabled={busy}
                      aria-label={t('Edit weight (current: {{weight}})', {
                        weight: node.weight,
                      })}
                    />
                  }
                  className='text-muted-foreground hover:border-primary/50 hover:text-primary h-5 cursor-pointer px-1.5 font-mono text-[11px] font-normal tabular-nums transition-colors'
                  title={t('Edit weight (current: {{weight}})', {
                    weight: node.weight,
                  })}
                />
              }
            >
              W{formatNumber(node.weight, locale)}
            </PopoverTrigger>
            <PopoverContent align='start' className='w-auto p-2.5'>
              <form
                onSubmit={(e) => {
                  e.preventDefault()
                  void handleSaveWeight()
                }}
                className='flex flex-col gap-2'
              >
                <Label htmlFor={weightInputId} className='text-xs font-medium'>
                  {t('Weight')}
                </Label>
                <div className='flex items-center gap-1.5'>
                  <Input
                    id={weightInputId}
                    type='number'
                    min={ROUTING_LIMITS.weight.min}
                    max={ROUTING_LIMITS.weight.max}
                    step={1}
                    value={weightDraft}
                    onChange={(e) => setWeightDraft(e.target.value)}
                    disabled={busy}
                    className='h-7 w-24 font-mono text-xs tabular-nums'
                    autoFocus
                  />
                  <Button
                    type='submit'
                    size='sm'
                    className='h-7 px-2.5 text-xs'
                    disabled={busy || !isWeightDraftValid}
                  >
                    {weightSaving ? (
                      <Loader2
                        className='size-3.5 animate-spin'
                        aria-hidden='true'
                      />
                    ) : (
                      t('Save')
                    )}
                  </Button>
                </div>
                <p className='text-muted-foreground max-w-56 text-xs'>
                  {t(ROUTING_LIMITS.weight.message)}{' '}
                  {parsedWeight === 0 &&
                    t('Channels with zero weight can still receive requests.')}
                </p>
              </form>
            </PopoverContent>
          </Popover>
        ) : (
          node.weight != null &&
          !node.weight_defaulted && (
            <Badge
              variant='outline'
              className='text-muted-foreground h-5 px-1.5 font-mono text-[11px] font-normal tabular-nums'
              title={`${t('Weight')}: ${formatNumber(node.weight, locale)}`}
            >
              W{formatNumber(node.weight, locale)}
            </Badge>
          )
        )}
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
      )}
    </div>
  )
}

export function ModelRoutingView() {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const search = route.useSearch()
  const navigate = route.useNavigate()
  const {
    providerSearch,
    sensitiveVisible,
    setSensitiveVisible,
    setCurrentRow,
    setOpen,
  } = useChannels()
  const currentUser = useAuthStore((s) => s.auth.user)
  const queryClient = useQueryClient()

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

  const exactModel = search.model?.trim() || ''
  const [keywordInput, setKeywordInput] = useState('')
  const { search: pendingKeyword, setKeyword: setPendingKeyword } =
    usePrivateChannelSearch()
  const [editingChannelId, setEditingChannelId] = useState<number | null>(null)
  const [simulateDialogOpen, setSimulateDialogOpen] = useState(false)
  const [busyChannelActions, setBusyChannelActions] = useState<
    Record<number, ChannelBusyAction>
  >({})
  const inFlightChannelIdsRef = useRef<Set<number>>(new Set())
  const editRequestSeqRef = useRef(0)
  const isMountedRef = useRef(true)
  const isComposingRef = useRef(false)
  const debouncedKeyword = useDebounce(pendingKeyword, 250)

  useEffect(() => {
    isMountedRef.current = true
    return () => {
      isMountedRef.current = false
      editRequestSeqRef.current += 1
    }
  }, [])

  useEffect(
    () =>
      observeChannelAccess(queryClient, () => {
        setSimulateDialogOpen(false)
      }),
    [queryClient]
  )

  const runChannelAction = useCallback(
    async (
      channelId: number,
      action: ChannelBusyAction,
      task: () => Promise<void>
    ) => {
      if (inFlightChannelIdsRef.current.has(channelId)) {
        return
      }
      inFlightChannelIdsRef.current.add(channelId)
      setBusyChannelActions((prev) => ({ ...prev, [channelId]: action }))
      try {
        await task()
      } finally {
        inFlightChannelIdsRef.current.delete(channelId)
        if (isMountedRef.current) {
          setBusyChannelActions((prev) => {
            if (!(channelId in prev)) return prev
            const next = { ...prev }
            delete next[channelId]
            return next
          })
        }
      }
    },
    []
  )

  const rawGroup = search.group?.[0]?.trim() ?? ''
  const groupFilter = rawGroup && rawGroup !== 'all' ? rawGroup : 'all'
  const disabledOnly = Boolean(search.disabledOnly)
  const singlePointOnly = !disabledOnly && Boolean(search.singlePointOnly)
  const rawStatus =
    search.status !== undefined
      ? search.status[0]
      : readStoredChannelStatusFilter()
  // History can restore a model-only filter after the supplier view has
  // persisted a conflicting status. Let the explicit health filter win.
  let statusFilter = 'all'
  if (
    !disabledOnly &&
    (rawStatus === 'enabled' || (rawStatus === 'disabled' && !singlePointOnly))
  ) {
    statusFilter = rawStatus
  }
  const rawType = search.type?.[0]
  const parsedType = rawType && rawType !== 'all' ? Number(rawType) : Number.NaN
  const typeFilter =
    Number.isInteger(parsedType) && parsedType > 0 ? parsedType : undefined
  const selectedVendor = search.vendor ?? ''

  const groupsQuery = useQuery(channelGroupOptions)
  const groupsData = groupsQuery.data
  const availableGroupNames = useMemo(
    () => groupsData?.data ?? [],
    [groupsData]
  )

  const queryParams = useMemo(
    () => ({
      model: exactModel || undefined,
      group: groupFilter !== 'all' ? groupFilter : undefined,
      status: statusFilter !== 'all' ? statusFilter : undefined,
      type: typeFilter,
      single_point_only: singlePointOnly || undefined,
      disabled_only: disabledOnly || undefined,
    }),
    [
      exactModel,
      groupFilter,
      statusFilter,
      typeFilter,
      singlePointOnly,
      disabledOnly,
    ]
  )

  const { data, isLoading, isFetching, isError, isPlaceholderData, refetch } =
    useQuery<GetModelRoutingResponse | null>({
      queryKey: channelsQueryKeys.modelRouting({
        ...queryParams,
        searchId: debouncedKeyword.id,
      }),
      gcTime: debouncedKeyword.keyword ? 0 : undefined,
      meta: channelSnapshotMeta,
      queryFn: async () =>
        requireServerSuccess(
          await getChannelModelRouting({
            ...queryParams,
            keyword: debouncedKeyword.keyword,
          })
        ),
      placeholderData: (prev) => prev,
    })

  const readOnlySnapshot = isError || isPlaceholderData || data === null
  useEffect(() => {
    if (readOnlySnapshot) {
      editRequestSeqRef.current++
      setEditingChannelId(null)
    }
  }, [readOnlySnapshot])

  const summary = data?.data?.summary
  const strategyInfo = getStrategyBadgeInfo(data?.data?.strategy, t)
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
    const requestSeq = ++editRequestSeqRef.current
    setEditingChannelId(channelId)
    try {
      const queryKey = channelsQueryKeys.detail(channelId)
      await queryClient.fetchQuery({
        queryKey,
        queryFn: async () => requireServerSuccess(await getChannel(channelId)),
        staleTime: 0,
        retry: false,
        meta: channelSnapshotMeta,
      })
      if (!isMountedRef.current || requestSeq !== editRequestSeqRef.current) {
        return
      }
      // A cancelled background detail read can resolve to its old data.
      // Revocation evicts that entry even before the view rerenders.
      const detail = queryClient.getQueryData<GetChannelResponse>(queryKey)
      if (detail?.data) {
        setCurrentRow(detail.data)
        setOpen('update-channel')
      }
    } catch (error) {
      if (!isMountedRef.current || requestSeq !== editRequestSeqRef.current) {
        return
      }
      handleServerError(error)
    } finally {
      if (isMountedRef.current && requestSeq === editRequestSeqRef.current) {
        setEditingChannelId(null)
      }
    }
  }

  const handleSupplierDrillDown = (supplierTag: string) => {
    const trimmed = supplierTag.trim()
    if (!trimmed) {
      return
    }
    providerSearch.setKeyword(trimmed)
    void navigate({
      search: (prev) => ({
        ...prev,
        view: 'provider',
        model: undefined,
        singlePointOnly: false,
        disabledOnly: false,
        page: undefined,
      }),
    })
  }

  const updateRouteFilters = (patch: {
    vendor?: string
    singlePointOnly?: boolean
    disabledOnly?: boolean
    model?: string | undefined
    group?: string[] | undefined
    status?: string[] | undefined
    type?: string[] | undefined
  }) => {
    if ('status' in patch) {
      syncChannelStatusFilterStorage(patch.status?.[0])
    }
    void navigate({
      search: (prev) => ({
        ...prev,
        ...patch,
      }),
      replace: true,
    })
  }

  const formatGroupTooltipList = (groups: string[]): string =>
    sensitiveVisible
      ? groups.map((g) => getChannelGroupFilterOptionLabel(g, t)).join(', ')
      : SENSITIVE_MASK

  const getModelHealthBadge = (
    item: ModelRoutingItem
  ): {
    label: string
    variant: 'danger' | 'warning' | 'success'
    tooltip?: string
  } => {
    if (item.enabled_count === 0) {
      return { label: t('Unavailable'), variant: 'danger' }
    }
    if ((item.unavailable_groups?.length ?? 0) > 0) {
      return {
        label: t('Partial Outage'),
        variant: 'danger',
        tooltip: t('Unavailable in groups: {{groups}}', {
          groups: formatGroupTooltipList(item.unavailable_groups ?? []),
        }),
      }
    }
    if (item.single_point || item.enabled_count === 1) {
      const singlePointGroups = item.single_point_groups ?? []
      return {
        label: t('Single-Point'),
        variant: 'warning',
        tooltip:
          singlePointGroups.length > 0
            ? t('Single-point in groups: {{groups}}', {
                groups: formatGroupTooltipList(singlePointGroups),
              })
            : undefined,
      }
    }
    return {
      label:
        statusFilter === 'disabled'
          ? t('Healthy')
          : t('{{count}} routes', {
              count: formatNumber(item.enabled_count, locale),
            }),
      variant: 'success',
    }
  }

  const renderChannelChain = (
    modelName: string,
    channels: ModelRoutingChannel[]
  ) => (
    <div className='flex flex-wrap items-center gap-2'>
      {channels.map((node, index) => {
        const prev = index > 0 ? channels[index - 1] : null
        const samePoolAsPrev =
          prev != null &&
          (prev.pool_id === undefined ||
            node.pool_id === undefined ||
            prev.pool_id === node.pool_id)
        const sameTierAsPrev =
          prev != null &&
          samePoolAsPrev &&
          prev.tier_rank > 0 &&
          prev.tier_rank === node.tier_rank

        return (
          <div
            key={`${modelName}-${node.pool_id ?? 0}-${node.id}`}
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
                  <ArrowRight className='size-3.5' aria-hidden='true' />
                )}
              </span>
            )}
            <RoutingChannelNode
              modelName={modelName}
              node={node}
              sensitiveVisible={sensitiveVisible}
              canWrite={canWrite && !readOnlySnapshot}
              canOperate={canOperate && !readOnlySnapshot}
              isEditing={editingChannelId === node.id}
              busyAction={busyChannelActions[node.id] ?? null}
              onRunAction={runChannelAction}
              onEditChannel={(id) => void handleEditChannel(id)}
              onSupplierClick={handleSupplierDrillDown}
            />
          </div>
        )
      })}
    </div>
  )

  const renderDisabledPool = (
    modelName: string,
    disabledChannels: ModelRoutingChannel[]
  ) => (
    <div
      data-routing-pool='disabled'
      className='bg-muted/15 border-border/50 space-y-1.5 rounded-md border border-dashed px-2.5 py-2'
    >
      <StatusBadge
        label={t('Disabled')}
        variant='neutral'
        size='sm'
        copyable={false}
        showDot={false}
      />
      <div className='flex flex-wrap items-center gap-2'>
        {disabledChannels.map((node) => (
          <RoutingChannelNode
            key={`${modelName}-${node.pool_id ?? 0}-${node.id}`}
            modelName={modelName}
            node={node}
            sensitiveVisible={sensitiveVisible}
            canWrite={canWrite && !readOnlySnapshot}
            canOperate={canOperate && !readOnlySnapshot}
            isEditing={editingChannelId === node.id}
            busyAction={busyChannelActions[node.id] ?? null}
            onRunAction={runChannelAction}
            onEditChannel={(id) => void handleEditChannel(id)}
            onSupplierClick={handleSupplierDrillDown}
          />
        ))}
      </div>
    </div>
  )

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
  } else if (isError && !data) {
    routingListContent = (
      <div className='rounded-lg border p-6'>
        <ErrorState
          title={t('Failed to load model routing')}
          description={t(
            'Unable to fetch model routing chains. Please check your connection and try again.'
          )}
          onRetry={() => void refetch()}
        />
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
          const healthBadge = getModelHealthBadge(item)
          const enabledChannels: ModelRoutingChannel[] = []
          const disabledChannels: ModelRoutingChannel[] = []
          const ungrouped: ModelRoutingChannel[] = []

          for (const ch of item.channels) {
            if (ch.status === CHANNEL_STATUS.ENABLED && ch.tier_rank > 0) {
              if (parseGroupsList(ch.group).length === 0) ungrouped.push(ch)
              else enabledChannels.push(ch)
            } else {
              disabledChannels.push(ch)
            }
          }

          const enabledPoolMap = new Map<
            number,
            {
              poolId: number
              poolGroup: string
              channels: ModelRoutingChannel[]
            }
          >()
          for (const ch of enabledChannels) {
            const poolId =
              typeof ch.pool_id === 'number' && ch.pool_id > 0 ? ch.pool_id : 1
            const poolGroup = ch.pool_group?.trim() ?? ''
            const existing = enabledPoolMap.get(poolId)
            if (existing) {
              if (!existing.poolGroup && poolGroup) {
                existing.poolGroup = poolGroup
              }
              existing.channels.push(ch)
            } else {
              enabledPoolMap.set(poolId, {
                poolId,
                poolGroup,
                channels: [ch],
              })
            }
          }
          const hasMultiplePools =
            groupFilter === 'all' && enabledPoolMap.size > 1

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
                  {healthBadge.tooltip ? (
                    <Tooltip>
                      <TooltipTrigger
                        render={<span className='inline-flex shrink-0' />}
                      >
                        <StatusBadge
                          label={healthBadge.label}
                          variant={healthBadge.variant}
                          size='sm'
                          copyable={false}
                          className='cursor-help'
                        />
                      </TooltipTrigger>
                      <TooltipContent side='top' className='max-w-xs'>
                        {healthBadge.tooltip}
                      </TooltipContent>
                    </Tooltip>
                  ) : (
                    <StatusBadge
                      label={healthBadge.label}
                      variant={healthBadge.variant}
                      size='sm'
                      copyable={false}
                    />
                  )}
                  {statusFilter === 'disabled' && (
                    <span className='text-muted-foreground text-xs'>
                      {t(
                        '{{enabled}} enabled in total, showing {{visible}} disabled',
                        {
                          enabled: formatNumber(item.enabled_count, locale),
                          visible: formatNumber(
                            new Set(
                              item.channels
                                .filter(
                                  (ch) => ch.status !== CHANNEL_STATUS.ENABLED
                                )
                                .map((ch) => ch.id)
                            ).size,
                            locale
                          ),
                        }
                      )}
                    </span>
                  )}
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

              {ungrouped.length > 0 && (
                <div className='space-y-2'>
                  <StatusBadge
                    label={t('No group')}
                    variant='warning'
                    size='sm'
                    copyable={false}
                  />
                  {ungrouped.map((ch) => (
                    <div key={ch.id}>
                      {renderChannelChain(item.model, [ch])}
                    </div>
                  ))}
                </div>
              )}
              {/* Ordered routing chain(s) */}
              {hasMultiplePools ? (
                <div className='space-y-2'>
                  {[...enabledPoolMap.values()].map((pool) => {
                    const poolGroups = resolvePoolGroups(
                      pool.poolGroup,
                      pool.channels
                    )
                    const isPoolSinglePoint = pool.channels.length === 1
                    return (
                      <div
                        key={`${item.model}-pool-${pool.poolId}`}
                        data-routing-pool={pool.poolId}
                        className='bg-muted/20 border-border/60 space-y-1.5 rounded-md border px-2.5 py-2'
                      >
                        {(poolGroups.length > 0 || isPoolSinglePoint) && (
                          <div className='flex flex-wrap items-center gap-1.5'>
                            {poolGroups.map((g) => (
                              <ChannelGroupBadge
                                key={g}
                                group={g}
                                sensitiveVisible={sensitiveVisible}
                                size='sm'
                              />
                            ))}
                            {isPoolSinglePoint && (
                              <StatusBadge
                                label={t('Single-Point')}
                                variant='warning'
                                size='sm'
                                copyable={false}
                              />
                            )}
                          </div>
                        )}
                        {renderChannelChain(item.model, pool.channels)}
                      </div>
                    )
                  })}
                  {disabledChannels.length > 0 &&
                    renderDisabledPool(item.model, disabledChannels)}
                </div>
              ) : (
                <div className='space-y-2'>
                  {enabledChannels.length > 0 &&
                    renderChannelChain(item.model, enabledChannels)}
                  {disabledChannels.length > 0 &&
                    renderDisabledPool(item.model, disabledChannels)}
                </div>
              )}
            </section>
          )
        })}
      </div>
    )
  }

  const hasSelectedVendorInStats = vendorStats.some(
    (vendor) => vendor.key === selectedVendor
  )
  const selectedVendorLabel = useMemo(() => {
    if (!selectedVendor) return ''
    if (selectedVendor === OTHER_VENDOR_KEY) return t('Other')
    return (
      vendorStats.find((vendor) => vendor.key === selectedVendor)?.label ??
      selectedVendor
    )
  }, [selectedVendor, vendorStats, t])
  const typeFilterLabel =
    typeFilter !== undefined ? t(getChannelTypeLabel(typeFilter)) : ''

  const groupSelectItems = useMemo(() => {
    const groups = groupsData?.data ?? []
    const items = [
      { value: 'all', label: t('All Groups') },
      ...groups.map((g) => ({
        value: g,
        label: sensitiveVisible
          ? getChannelGroupFilterOptionLabel(g, t)
          : SENSITIVE_MASK,
      })),
    ]
    if (groupFilter !== 'all' && !groups.includes(groupFilter)) {
      items.push({
        value: groupFilter,
        label: sensitiveVisible
          ? getChannelGroupFilterOptionLabel(groupFilter, t)
          : SENSITIVE_MASK,
      })
    }
    return items
  }, [groupsData, groupFilter, sensitiveVisible, t])

  const statusSelectItems = useMemo(
    () => [
      { value: 'all', label: t('All Status') },
      { value: 'enabled', label: t('Enabled') },
      { value: 'disabled', label: t('Disabled') },
    ],
    [t]
  )

  if (data === null) {
    return (
      <ErrorState
        title={t('You do not have permission to perform this action.')}
        onRetry={() => void refetch()}
      />
    )
  }
  return (
    <TooltipProvider delay={200}>
      <div className='flex h-full min-h-0 flex-1 flex-col gap-3'>
        {/* Health summary strip */}
        <div className='flex flex-wrap items-center gap-2'>
          <Button
            type='button'
            variant={
              !singlePointOnly &&
              !disabledOnly &&
              statusFilter === 'all' &&
              typeFilter === undefined &&
              !exactModel
                ? 'secondary'
                : 'outline'
            }
            size='sm'
            className='h-8 gap-1.5 text-xs'
            onClick={() => {
              updateRouteFilters({
                status: undefined,
                type: undefined,
                model: undefined,
                singlePointOnly: false,
                disabledOnly: false,
              })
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
              !singlePointOnly && !disabledOnly && statusFilter === 'enabled'
                ? 'secondary'
                : 'outline'
            }
            size='sm'
            className='h-8 gap-1.5 text-xs'
            onClick={() => {
              updateRouteFilters({
                status: ['enabled'],
                singlePointOnly: false,
                disabledOnly: false,
              })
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

          <Tooltip>
            <TooltipTrigger
              render={
                <Button
                  type='button'
                  variant={singlePointOnly ? 'secondary' : 'outline'}
                  size='sm'
                  className='h-8 gap-1.5 text-xs'
                  onClick={() => {
                    const nextSinglePoint = !singlePointOnly
                    updateRouteFilters(
                      nextSinglePoint
                        ? {
                            singlePointOnly: true,
                            disabledOnly: false,
                            status: undefined,
                          }
                        : { singlePointOnly: false }
                    )
                  }}
                />
              }
            >
              <AlertTriangle
                className='size-3.5 text-amber-500'
                aria-hidden='true'
              />
              <span>{t('Single-Point')}</span>
              <Badge variant='outline' className='h-5 px-1.5 tabular-nums'>
                {formatNumber(summary?.single_point_models ?? 0, locale)}
              </Badge>
            </TooltipTrigger>
            <TooltipContent side='top' className='max-w-xs'>
              {t(
                'Models where at least one serving group has only 1 enabled route'
              )}
            </TooltipContent>
          </Tooltip>

          {((summary?.disabled_only_models ?? 0) > 0 || disabledOnly) && (
            <Tooltip>
              <TooltipTrigger
                render={
                  <Button
                    type='button'
                    variant={disabledOnly ? 'secondary' : 'outline'}
                    size='sm'
                    className='h-8 gap-1.5 text-xs'
                    onClick={() => {
                      const nextDisabledOnly = !disabledOnly
                      updateRouteFilters(
                        nextDisabledOnly
                          ? {
                              disabledOnly: true,
                              singlePointOnly: false,
                              status: undefined,
                            }
                          : { disabledOnly: false }
                      )
                    }}
                  />
                }
              >
                <span>{t('Unavailable')}</span>
                <Badge
                  variant='outline'
                  className='text-destructive h-5 px-1.5 tabular-nums'
                >
                  {formatNumber(summary?.disabled_only_models ?? 0, locale)}
                </Badge>
              </TooltipTrigger>
              <TooltipContent side='top'>
                {t('Models with 0 enabled channels')}
              </TooltipContent>
            </Tooltip>
          )}

          {strategyInfo && (
            <Tooltip>
              <TooltipTrigger
                render={<span className='inline-flex items-center' />}
              >
                <Badge
                  variant='outline'
                  data-slot='routing-strategy-badge'
                  className='bg-muted/30 h-8 gap-1.5 rounded-md px-2.5 text-xs font-normal'
                >
                  <span className='text-muted-foreground'>
                    {t('Routing Strategy')}:
                  </span>
                  <span className='font-medium'>{strategyInfo.label}</span>
                </Badge>
              </TooltipTrigger>
              {strategyInfo.description && (
                <TooltipContent side='top' className='max-w-xs'>
                  {strategyInfo.description}
                </TooltipContent>
              )}
            </Tooltip>
          )}

          {selectedVendor && (
            <Badge
              variant='secondary'
              data-slot='vendor-scope-indicator'
              className='h-7 gap-1 px-2 text-xs font-normal'
            >
              <span>
                {t('Filtered by vendor: {{vendor}} ({{count}})', {
                  vendor: selectedVendorLabel,
                  count: formatNumber(filteredItems.length, locale),
                })}
              </span>
            </Badge>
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
              autoComplete='off'
              onChange={(e) => {
                const next = e.target.value
                setKeywordInput(next)
                if (!isComposingRef.current) {
                  setPendingKeyword(next)
                  if (exactModel) {
                    updateRouteFilters({ model: undefined })
                  }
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
                if (exactModel) {
                  updateRouteFilters({ model: undefined })
                }
              }}
              placeholder={t('Filter by model, supplier, or channel...')}
              className='h-8 pl-8 text-xs'
            />
          </div>

          {exactModel && (
            <Button
              type='button'
              variant='secondary'
              size='sm'
              data-slot='active-model-filter-chip'
              className='h-8 max-w-[260px] gap-1.5 px-2.5 text-xs'
              onClick={() => updateRouteFilters({ model: undefined })}
              aria-label={t('Clear model filter: {{model}}', {
                model: exactModel,
              })}
            >
              <span className='shrink-0'>{t('Model')}:</span>
              <span className='truncate font-mono'>{exactModel}</span>
              <X
                className='text-muted-foreground size-3.5 shrink-0'
                aria-hidden='true'
              />
            </Button>
          )}

          <Select
            value={groupFilter}
            items={groupSelectItems}
            onValueChange={(value) => {
              const nextGroup = value ?? 'all'
              updateRouteFilters({
                group: nextGroup !== 'all' ? [nextGroup] : undefined,
              })
            }}
          >
            <SelectTrigger className='h-8 w-[170px] text-xs'>
              <SelectValue placeholder={t('All Groups')} />
            </SelectTrigger>
            <SelectContent>
              {groupSelectItems.map((option) => (
                <SelectItem key={option.value} value={option.value}>
                  {option.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>

          <Select
            value={statusFilter}
            items={statusSelectItems}
            onValueChange={(value) => {
              const nextStatus = value ?? 'all'
              if (nextStatus === 'disabled') {
                updateRouteFilters({
                  status: ['disabled'],
                  singlePointOnly: false,
                  disabledOnly: false,
                })
                return
              }
              if (nextStatus === 'enabled') {
                updateRouteFilters({
                  status: ['enabled'],
                  disabledOnly: false,
                })
                return
              }
              updateRouteFilters({ status: undefined })
            }}
          >
            <SelectTrigger className='h-8 w-[130px] text-xs'>
              <SelectValue placeholder={t('Status')} />
            </SelectTrigger>
            <SelectContent>
              {statusSelectItems.map((option) => (
                <SelectItem key={option.value} value={option.value}>
                  {option.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>

          {typeFilter !== undefined && (
            <Button
              type='button'
              variant='secondary'
              size='sm'
              data-slot='active-type-filter-chip'
              className='h-8 gap-1.5 px-2.5 text-xs'
              onClick={() => updateRouteFilters({ type: undefined })}
              aria-label={t('Clear type filter: {{type}}', {
                type: typeFilterLabel,
              })}
            >
              <ChannelTypeLogo type={typeFilter} size={14} />
              <span>
                {t('Type')}: {typeFilterLabel}
              </span>
              <X
                className='text-muted-foreground size-3.5'
                aria-hidden='true'
              />
            </Button>
          )}

          <Button
            type='button'
            variant='outline'
            size='sm'
            className='h-8 gap-1.5 px-2.5 text-xs'
            onClick={() => setSimulateDialogOpen(true)}
          >
            <Play className='size-3.5' aria-hidden='true' />
            <span>{t('Simulate')}</span>
          </Button>

          <Tooltip>
            <TooltipTrigger
              render={
                <Button
                  type='button'
                  variant='ghost'
                  size='icon'
                  onClick={() => setSensitiveVisible(!sensitiveVisible)}
                  aria-label={sensitiveVisible ? t('Hide') : t('Show')}
                  className='text-muted-foreground hover:text-foreground size-8'
                />
              }
            >
              {sensitiveVisible ? (
                <Eye className='size-4' aria-hidden='true' />
              ) : (
                <EyeOff className='size-4' aria-hidden='true' />
              )}
            </TooltipTrigger>
            <TooltipContent>
              {sensitiveVisible ? t('Hide') : t('Show')}
            </TooltipContent>
          </Tooltip>

          <Tooltip>
            <TooltipTrigger
              render={
                <Button
                  type='button'
                  variant='ghost'
                  size='icon'
                  className='text-muted-foreground hover:text-foreground size-8'
                  onClick={() => {
                    if (groupsQuery.isError) void groupsQuery.refetch()
                    void refetch()
                  }}
                  aria-label={t('Refresh')}
                  aria-busy={isFetching}
                />
              }
            >
              <RefreshCw
                className={cn('size-4', isFetching && 'animate-spin')}
                aria-hidden='true'
              />
            </TooltipTrigger>
            <TooltipContent>{t('Refresh')}</TooltipContent>
          </Tooltip>
        </div>

        {isError && data && (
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
        <p className='text-muted-foreground text-xs'>
          {t(
            'Health covers all priorities. Shares are estimates within one tier and exclude live health, latency and circuit breakers.'
          )}
        </p>
        {/* Model vendor horizontal pills */}
        {(vendorStats.length > 1 || Boolean(selectedVendor)) && (
          <div
            data-slot='vendor-filter-bar'
            className='flex flex-nowrap items-center gap-1.5 overflow-x-auto pb-1 md:flex-wrap md:overflow-visible md:pb-0'
          >
            <Button
              type='button'
              variant={!selectedVendor ? 'secondary' : 'outline'}
              size='sm'
              className='h-7 shrink-0 px-2.5 text-xs'
              onClick={() => updateRouteFilters({ vendor: '' })}
            >
              {t('All Vendors')} ({formatNumber(allItems.length, locale)})
            </Button>
            {vendorStats.map((vendor) => (
              <Button
                key={vendor.key}
                type='button'
                variant={
                  selectedVendor === vendor.key ? 'secondary' : 'outline'
                }
                size='sm'
                className='h-7 shrink-0 gap-1.5 px-2.5 text-xs'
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
                className='h-7 shrink-0 gap-1.5 px-2.5 text-xs'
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

      <RoutingSimulateDialog
        open={simulateDialogOpen}
        onOpenChange={setSimulateDialogOpen}
        availableGroups={availableGroupNames}
        initialModel={exactModel || undefined}
        initialGroup={groupFilter}
        sensitiveVisible={sensitiveVisible}
      />
    </TooltipProvider>
  )
}
