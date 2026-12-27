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
import { useQueryClient } from '@tanstack/react-query'
import type { TFunction } from 'i18next'
import { CheckCircle2, Loader2, Play, XCircle } from 'lucide-react'
import { useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Combobox } from '@/components/ui/combobox'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'
import { requireServerSuccess } from '@/lib/server-error-message'
import { cn } from '@/lib/utils'

import { simulateChannelModelRouting } from '../../api'
import {
  channelSnapshotMeta,
  channelsQueryKeys,
  getChannelGroupFilterOptionLabel,
} from '../../lib'
import type { ModelRoutingTierRole, RoutingSimulationResult } from '../../types'
import { ChannelGroupBadge } from '../channel-group-badge'

const FOLLOW_USER_GROUP_VALUE = '__follow_user_group__'
const SENSITIVE_MASK = '••••'

const ENDPOINT_OPTIONS = [
  '/v1/chat/completions',
  '/v1/responses',
  '/v1/messages',
  '/v1/images/generations',
  '/v1/images/edits',
  '/v1/video/generations',
  '/v1/videos',
  '/v1/embeddings',
  '/v1/audio/speech',
] as const

const ENDPOINT_COMBOBOX_OPTIONS = ENDPOINT_OPTIONS.map((ep) => ({
  value: ep,
  label: ep,
}))

type SimulationParamsSnapshot = {
  model: string
  endpoint: string
  userGroup: string
  tokenGroup: string
  tokenAutoGroups: string
  modelLimits: string
}

type RoutingSimulateDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  availableGroups: string[]
  initialModel?: string
  initialGroup?: string
  sensitiveVisible?: boolean
}

function formatRatioValue(
  value: number,
  locale: string | undefined,
  maximumFractionDigits: number
): string {
  return new Intl.NumberFormat(locale, { maximumFractionDigits }).format(value)
}

function getTierRoleLabel(
  role: ModelRoutingTierRole,
  tierRank: number,
  estimatedShare: number,
  locale: string | undefined,
  t: TFunction
): string {
  switch (role) {
    case 'primary':
      return t('Primary')
    case 'co_primary':
      return t('Co-Primary · {{percent}}%', {
        percent: formatNumber(Math.round(estimatedShare * 100), locale),
      })
    case 'backup':
      return `${t('Backup')} #${formatNumber(tierRank, locale)}`
    case 'fallback':
      return `${t('Fallback')} #${formatNumber(tierRank, locale)}`
    case 'disabled':
    default:
      return t('Disabled')
  }
}

function getBlockedReasonLabel(
  reason: string | undefined,
  t: TFunction
): string {
  switch (reason) {
    case 'token_group_forbidden':
      return t('Token group is not permitted for this user group')
    case 'token_group_deprecated':
      return t('Token group has no configured group ratio')
    case 'model_not_in_token_limits':
      return t('Model is excluded by token model limits')
    case 'no_usable_auto_groups':
      return t('No selectable Auto groups are available for this user group')
    case 'video_model_chat_unsupported':
      return t('Video-only model cannot be routed through a chat endpoint')
    case 'model_price_not_configured':
      return t(
        'Model billing price is not configured (blocked outside self-use mode)'
      )
    case 'no_available_channel':
      return t(
        'Model is configured but all channels in the resolved groups are disabled or filtered out'
      )
    case 'model_not_found':
      return t('No channel in the resolved groups serves this model')
    default:
      return reason || t('Routing blocked')
  }
}

function RoutingSimulateDialogBody(props: {
  availableGroups: string[]
  initialModel?: string
  initialGroup?: string
  sensitiveVisible: boolean
}) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const queryClient = useQueryClient()

  const initialUserGroup =
    props.initialGroup &&
    props.initialGroup !== 'all' &&
    props.initialGroup !== 'auto'
      ? props.initialGroup
      : 'default'
  const initialTokenGroup =
    props.initialGroup === 'auto' ? 'auto' : FOLLOW_USER_GROUP_VALUE

  const [userGroup, setUserGroup] = useState(initialUserGroup)
  const [tokenGroup, setTokenGroup] = useState(initialTokenGroup)
  const [tokenAutoGroups, setTokenAutoGroups] = useState('')
  const [modelName, setModelName] = useState(props.initialModel ?? '')
  const [endpoint, setEndpoint] = useState<string>('/v1/chat/completions')
  const [modelLimits, setModelLimits] = useState('')
  const [isSimulating, setIsSimulating] = useState(false)
  const [result, setResult] = useState<RoutingSimulationResult | null>(null)
  const [simulatedSnapshot, setSimulatedSnapshot] =
    useState<SimulationParamsSnapshot | null>(null)
  const requestSeqRef = useRef(0)

  useEffect(() => {
    return () => {
      requestSeqRef.current += 1
    }
  }, [])

  const currentSnapshot = useMemo<SimulationParamsSnapshot>(
    () => ({
      model: modelName.trim(),
      endpoint: endpoint.trim() || '/v1/chat/completions',
      userGroup: userGroup.trim() || 'default',
      tokenGroup: tokenGroup === FOLLOW_USER_GROUP_VALUE ? '' : tokenGroup,
      tokenAutoGroups: tokenGroup === 'auto' ? tokenAutoGroups.trim() : '',
      modelLimits: modelLimits.trim(),
    }),
    [endpoint, modelLimits, modelName, tokenAutoGroups, tokenGroup, userGroup]
  )

  const groupOptions = useMemo(() => {
    const seen = new Set<string>(['default'])
    if (userGroup.trim() && userGroup.trim() !== 'auto') {
      seen.add(userGroup.trim())
    }
    for (const g of props.availableGroups) {
      const trimmed = g.trim()
      if (trimmed && trimmed !== 'auto') {
        seen.add(trimmed)
      }
    }
    return [...seen]
  }, [props.availableGroups, userGroup])

  const userGroupSelectItems = useMemo(() => {
    let maskIndex = 0
    return groupOptions.map((g) => {
      if (props.sensitiveVisible || g === 'default') {
        return {
          value: g,
          label: getChannelGroupFilterOptionLabel(g, t),
        }
      }
      maskIndex += 1
      return {
        value: g,
        label: `${SENSITIVE_MASK} #${formatNumber(maskIndex, locale)}`,
      }
    })
  }, [groupOptions, locale, props.sensitiveVisible, t])

  const tokenGroupOptions = useMemo(
    () => [
      { value: FOLLOW_USER_GROUP_VALUE, label: t('Follow user group') },
      { value: 'auto', label: 'auto' },
      ...userGroupSelectItems,
    ],
    [t, userGroupSelectItems]
  )

  const handleSimulate = async (event: React.FormEvent) => {
    event.preventDefault()
    if (!currentSnapshot.model) {
      return
    }
    const submittedSnapshot = { ...currentSnapshot }
    const seq = ++requestSeqRef.current
    setIsSimulating(true)
    const params = {
      model: submittedSnapshot.model,
      user_group: submittedSnapshot.userGroup,
      token_group: submittedSnapshot.tokenGroup,
      token_auto_groups: submittedSnapshot.tokenAutoGroups,
      endpoint: submittedSnapshot.endpoint,
      model_limits: submittedSnapshot.modelLimits,
    }
    try {
      const response = await queryClient.fetchQuery({
        queryKey: [...channelsQueryKeys.modelRoutings(), 'simulate', params],
        queryFn: async () =>
          requireServerSuccess(await simulateChannelModelRouting(params)),
        staleTime: 0,
        gcTime: 0,
        retry: false,
        meta: channelSnapshotMeta,
      })
      if (seq !== requestSeqRef.current) return
      const nextResult = response.data ?? null
      setResult(nextResult)
      setSimulatedSnapshot(nextResult ? submittedSnapshot : null)
    } catch (error) {
      if (seq !== requestSeqRef.current) return
      setResult(null)
      setSimulatedSnapshot(null)
      handleServerError(error, t('Failed to simulate routing'))
    } finally {
      if (seq === requestSeqRef.current) {
        setIsSimulating(false)
      }
    }
  }

  const isResultStale =
    result !== null &&
    simulatedSnapshot !== null &&
    (currentSnapshot.model !== simulatedSnapshot.model ||
      currentSnapshot.endpoint !== simulatedSnapshot.endpoint ||
      currentSnapshot.userGroup !== simulatedSnapshot.userGroup ||
      currentSnapshot.tokenGroup !== simulatedSnapshot.tokenGroup ||
      currentSnapshot.tokenAutoGroups !== simulatedSnapshot.tokenAutoGroups ||
      currentSnapshot.modelLimits !== simulatedSnapshot.modelLimits)

  const selectedGroupRatio =
    result?.selected_group_ratio ??
    result?.groups.find((g) => g.selected)?.group_ratio

  return (
    <>
      <form onSubmit={handleSimulate} className='flex flex-col gap-4'>
        <div className='grid gap-3 sm:grid-cols-2'>
          <div className='flex flex-col gap-1.5'>
            <Label htmlFor='sim-model'>{t('Model')}</Label>
            <Input
              id='sim-model'
              value={modelName}
              onChange={(e) => setModelName(e.target.value)}
              placeholder={t('e.g. gpt-4o, claude-sonnet-4.6')}
              required
            />
          </div>
          <div className='flex flex-col gap-1.5'>
            <Label htmlFor='sim-endpoint'>{t('Endpoint')}</Label>
            <Combobox
              id='sim-endpoint'
              options={ENDPOINT_COMBOBOX_OPTIONS}
              value={endpoint}
              onValueChange={(value) => setEndpoint(value ?? '')}
              allowCustomValue
              openOnFocus={false}
              placeholder='/v1/chat/completions'
              className='w-full'
            />
          </div>
          <div className='flex flex-col gap-1.5'>
            <Label htmlFor='sim-user-group'>{t('User Group')}</Label>
            <Select
              value={userGroup}
              items={userGroupSelectItems}
              onValueChange={(value) => {
                if (value) setUserGroup(value)
              }}
            >
              <SelectTrigger id='sim-user-group' className='w-full'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {userGroupSelectItems.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <div className='flex flex-col gap-1.5'>
            <Label htmlFor='sim-token-group'>{t('Token Group')}</Label>
            <Select
              value={tokenGroup}
              items={tokenGroupOptions}
              onValueChange={(value) => {
                if (value) setTokenGroup(value)
              }}
            >
              <SelectTrigger id='sim-token-group' className='w-full'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {tokenGroupOptions.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          {tokenGroup === 'auto' && (
            <div className='flex flex-col gap-1.5 sm:col-span-2'>
              <Label htmlFor='sim-auto-groups'>
                {t('Custom Auto Groups (optional)')}
              </Label>
              <Input
                id='sim-auto-groups'
                value={tokenAutoGroups}
                onChange={(e) => setTokenAutoGroups(e.target.value)}
                placeholder={t('Comma-separated, e.g. vip,default')}
              />
            </div>
          )}
          <div className='flex flex-col gap-1.5 sm:col-span-2'>
            <Label htmlFor='sim-model-limits'>
              {t('Token Model Limits (optional)')}
            </Label>
            <Input
              id='sim-model-limits'
              value={modelLimits}
              onChange={(e) => setModelLimits(e.target.value)}
              placeholder={t(
                'Comma-separated allowed models (empty for allow all)'
              )}
            />
          </div>
        </div>

        <div className='flex justify-end'>
          <Button
            type='submit'
            size='sm'
            disabled={isSimulating || !modelName.trim()}
          >
            {isSimulating ? (
              <Loader2
                className='mr-1.5 size-4 animate-spin'
                aria-hidden='true'
              />
            ) : (
              <Play className='mr-1.5 size-4' aria-hidden='true' />
            )}
            {isSimulating ? t('Simulating...') : t('Run Simulation')}
          </Button>
        </div>
      </form>

      {result && (
        <div
          data-slot='routing-simulation-result'
          data-stale={isResultStale ? 'true' : undefined}
          className={cn(
            'mt-4 flex flex-col gap-3 border-t pt-4 transition-opacity',
            isResultStale && 'opacity-70'
          )}
        >
          <div className='flex flex-wrap items-center gap-2'>
            {result.allowed ? (
              <Badge variant='default' className='gap-1'>
                <CheckCircle2 className='size-3.5' aria-hidden='true' />
                {t('Allowed')}
              </Badge>
            ) : (
              <Badge variant='destructive' className='gap-1'>
                <XCircle className='size-3.5' aria-hidden='true' />
                {t('Blocked')}
              </Badge>
            )}
            <span className='text-muted-foreground font-mono text-xs'>
              {result.model || simulatedSnapshot?.model} ·{' '}
              {result.endpoint || simulatedSnapshot?.endpoint}
            </span>
            {result.selected_group && (
              <span className='text-muted-foreground flex items-center gap-1.5 text-xs'>
                <span>{t('Selected Group')}:</span>
                <ChannelGroupBadge
                  group={result.selected_group}
                  sensitiveVisible={props.sensitiveVisible}
                />
                {selectedGroupRatio !== undefined && (
                  <span>
                    ({formatRatioValue(selectedGroupRatio, locale, 4)}x)
                  </span>
                )}
              </span>
            )}
            <Badge variant={result.pricing_ready ? 'secondary' : 'outline'}>
              {result.pricing_ready
                ? t('Pricing configured')
                : t('Pricing unset')}
            </Badge>
            {isResultStale && (
              <Badge
                variant='outline'
                data-slot='routing-simulation-stale-badge'
                className='border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-400'
              >
                {t('Parameters changed — run simulation to refresh')}
              </Badge>
            )}
          </div>

          {!result.allowed && result.blocked_reason && (
            <div
              role='alert'
              className='border-destructive/30 bg-destructive/5 text-destructive rounded-md border px-3 py-2 text-xs'
            >
              {getBlockedReasonLabel(result.blocked_reason, t)}
            </div>
          )}

          {result.groups.length > 0 && (
            <div className='flex flex-col gap-2'>
              {result.groups.map((grp) => (
                <div key={grp.group} className='rounded-md border p-3 text-xs'>
                  <div className='flex flex-wrap items-center justify-between gap-2'>
                    <div className='flex items-center gap-2'>
                      <ChannelGroupBadge
                        group={grp.group}
                        sensitiveVisible={props.sensitiveVisible}
                      />
                      <span className='text-muted-foreground'>
                        {formatRatioValue(grp.group_ratio, locale, 4)}x
                      </span>
                      {grp.selected && (
                        <Badge variant='secondary'>{t('Selected')}</Badge>
                      )}
                      {!grp.chat_supported && (
                        <Badge variant='destructive'>
                          {t('Video-only (chat unsupported)')}
                        </Badge>
                      )}
                    </div>
                    <span className='text-muted-foreground tabular-nums'>
                      {t('{{count}} eligible channel(s)', {
                        count: formatNumber(grp.eligible_count, locale),
                      })}
                    </span>
                  </div>

                  {grp.channels.length > 0 && (
                    <div className='mt-2 flex flex-col gap-1.5'>
                      {grp.channels.map((ch) => (
                        <div
                          key={`${grp.group}-${ch.id}`}
                          className='bg-muted/40 flex flex-wrap items-center justify-between gap-2 rounded px-2.5 py-1.5'
                        >
                          <div className='flex min-w-0 items-center gap-2'>
                            <Badge variant='outline'>
                              {getTierRoleLabel(
                                ch.tier_role,
                                ch.tier_rank,
                                ch.estimated_share,
                                locale,
                                t
                              )}
                            </Badge>
                            <span className='truncate font-medium'>
                              #{ch.id}{' '}
                              {props.sensitiveVisible
                                ? ch.name
                                : SENSITIVE_MASK}
                            </span>
                            {ch.upstream_model && (
                              <span className='text-muted-foreground font-mono'>
                                →{' '}
                                {props.sensitiveVisible
                                  ? ch.upstream_model
                                  : SENSITIVE_MASK}
                              </span>
                            )}
                          </div>
                          <div className='text-muted-foreground flex items-center gap-3 tabular-nums'>
                            <span>
                              P{formatNumber(ch.priority, locale)} / W
                              {formatNumber(ch.weight, locale)}
                            </span>
                            {ch.cost_multiplier > 0 && (
                              <span>
                                K=
                                {formatRatioValue(
                                  ch.cost_multiplier,
                                  locale,
                                  3
                                )}
                              </span>
                            )}
                            {ch.tier_role !== 'co_primary' &&
                              ch.estimated_share > 0 && (
                                <span>
                                  {formatNumber(
                                    Math.round(ch.estimated_share * 100),
                                    locale
                                  )}
                                  %
                                </span>
                              )}
                          </div>
                        </div>
                      ))}
                    </div>
                  )}
                </div>
              ))}
            </div>
          )}
        </div>
      )}
    </>
  )
}

export function RoutingSimulateDialog(props: RoutingSimulateDialogProps) {
  const { t } = useTranslation()

  return (
    <Dialog
      open={props.open}
      onOpenChange={props.onOpenChange}
      title={t('Routing Dry-Run Simulator')}
      description={t(
        'Simulate how a user group, API key group, model, and endpoint resolve against live channels without sending upstream requests.'
      )}
      contentClassName='sm:max-w-3xl'
      footer={
        <Button
          type='button'
          variant='outline'
          onClick={() => props.onOpenChange(false)}
        >
          {t('Close')}
        </Button>
      }
    >
      {props.open && (
        <RoutingSimulateDialogBody
          availableGroups={props.availableGroups}
          initialModel={props.initialModel}
          initialGroup={props.initialGroup}
          sensitiveVisible={props.sensitiveVisible ?? true}
        />
      )}
    </Dialog>
  )
}
