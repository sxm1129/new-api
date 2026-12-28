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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertCircle,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  FolderArchive,
  Loader2,
  PlugZap,
  Save,
  Trash2,
} from 'lucide-react'
import {
  type KeyboardEvent,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
} from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { PasswordInput } from '@/components/password-input'
import { StatusBadge } from '@/components/status-badge'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/ui/collapsible'
import {
  Field,
  FieldDescription,
  FieldError,
  FieldGroup,
  FieldLabel,
} from '@/components/ui/field'
import { IconBadge } from '@/components/ui/icon-badge'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber, formatTimestampToDate } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'
import {
  createServerError,
  getServerErrorMessage,
  translateServerText,
} from '@/lib/server-error-message'

import {
  deleteChannelVolcAsset,
  getChannelVolcAsset,
  testChannelVolcAsset,
  upsertChannelVolcAsset,
} from '../../api'
import { channelsQueryKeys } from '../../lib/channel-actions'
import {
  buildVolcAssetPayload,
  EMPTY_VOLC_ASSET_DRAFT,
  extractVolcAssetTestLatencyMs,
  isVolcAssetDraftDirty,
  normalizeVolcAssetConfig,
  normalizeVolcAssetFlavor,
  requiresVolcAssetSecretReentry,
  validateVolcAssetDraft,
  volcAssetConfigToDraft,
  type VolcAssetDraft,
  type VolcAssetFieldErrors,
} from '../../lib/volc-asset'
import type { VolcAssetConfig, VolcAssetTestRequest } from '../../types'

type VolcAssetPanelProps = {
  channelId: number
  disabled: boolean
  onDirtyChange?: (dirty: boolean) => void
  onBusyChange?: (busy: boolean) => void
}

type TestFeedback = {
  status: 'success' | 'error'
  message: string
}

/**
 * Independent collapsible management card for Volcengine Asset Library
 * credentials stored separately from `channels.settings`.
 */
export function VolcAssetPanel(props: VolcAssetPanelProps) {
  const { t, i18n } = useTranslation()
  const queryClient = useQueryClient()
  const fieldIdPrefix = useId()
  const [open, setOpen] = useState(false)
  const [draft, setDraft] = useState<VolcAssetDraft>(EMPTY_VOLC_ASSET_DRAFT)
  const [baselineDraft, setBaselineDraft] = useState<VolcAssetDraft | null>(
    null
  )
  const [fieldErrors, setFieldErrors] = useState<VolcAssetFieldErrors>({})
  const [clearConfirmOpen, setClearConfirmOpen] = useState(false)
  const [testFeedback, setTestFeedback] = useState<TestFeedback | null>(null)
  const lastSyncedUpdatedAt = useRef(0)
  const hydratedChannelIdRef = useRef<number | null>(null)

  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)

  const query = useQuery({
    queryKey: channelsQueryKeys.volcAsset(props.channelId),
    queryFn: ({ signal }) => getChannelVolcAsset(props.channelId, signal),
    enabled: open && !props.disabled && props.channelId > 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    meta: { errorToast: false },
  })

  const isDirty = useMemo(
    () =>
      baselineDraft !== null
        ? isVolcAssetDraftDirty(draft, baselineDraft)
        : false,
    [draft, baselineDraft]
  )
  const isDirtyRef = useRef(false)

  useEffect(() => {
    isDirtyRef.current = isDirty
  }, [isDirty])

  useEffect(() => {
    if (
      hydratedChannelIdRef.current !== null &&
      hydratedChannelIdRef.current !== props.channelId
    ) {
      hydratedChannelIdRef.current = null
      lastSyncedUpdatedAt.current = 0
      isDirtyRef.current = false
      setDraft(EMPTY_VOLC_ASSET_DRAFT)
      setBaselineDraft(null)
      setFieldErrors({})
      setTestFeedback(null)
    }
  }, [props.channelId])

  useEffect(() => {
    if (!query.data) {
      return
    }
    const isChannelHydrated = hydratedChannelIdRef.current === props.channelId
    if (isChannelHydrated && isDirtyRef.current) {
      lastSyncedUpdatedAt.current = query.dataUpdatedAt
      return
    }
    if (
      isChannelHydrated &&
      query.dataUpdatedAt === lastSyncedUpdatedAt.current
    ) {
      return
    }
    hydratedChannelIdRef.current = props.channelId
    lastSyncedUpdatedAt.current = query.dataUpdatedAt
    const nextDraft = volcAssetConfigToDraft(query.data)
    setDraft(nextDraft)
    setBaselineDraft(nextDraft)
    setFieldErrors({})
  }, [props.channelId, query.data, query.dataUpdatedAt])

  const config: VolcAssetConfig | undefined = query.data
  const configured = config?.configured === true
  const hasSavedSecretKey = config?.has_secret_key === true
  const requiresSecretOnChange = requiresVolcAssetSecretReentry(draft, config)
  const secretKeyRequired = !hasSavedSecretKey || requiresSecretOnChange

  const flavorItems = useMemo(
    () => [
      { value: 'auto', label: t('Default (Auto)') },
      { value: 'volcengine', label: t('VolcEngine') },
      { value: 'shanhai', label: t('Shanhai') },
    ],
    [t]
  )

  const saveMutation = useMutation({
    mutationFn: async (currentDraft: VolcAssetDraft) => {
      const payload = buildVolcAssetPayload(currentDraft)
      const response = await upsertChannelVolcAsset(props.channelId, payload)
      if (!response.success) {
        throw createServerError(
          response,
          t('Failed to save asset library configuration')
        )
      }
      return response
    },
    onSuccess: (response, currentDraft) => {
      if (response.data) {
        const normalized = normalizeVolcAssetConfig(response.data)
        const nextDraft = volcAssetConfigToDraft(normalized)
        hydratedChannelIdRef.current = props.channelId
        isDirtyRef.current = false
        setDraft(nextDraft)
        setBaselineDraft(nextDraft)
        queryClient.setQueryData(
          channelsQueryKeys.volcAsset(props.channelId),
          normalized
        )
      } else {
        const savedDraft: VolcAssetDraft = {
          base_url: currentDraft.base_url.trim(),
          access_key_id: currentDraft.access_key_id.trim(),
          secret_key: '',
          project_name: currentDraft.project_name.trim(),
          default_group: currentDraft.default_group.trim(),
          provider_flavor: normalizeVolcAssetFlavor(
            currentDraft.provider_flavor
          ),
        }
        hydratedChannelIdRef.current = props.channelId
        isDirtyRef.current = false
        setDraft(savedDraft)
        setBaselineDraft(savedDraft)
        void queryClient.invalidateQueries({
          queryKey: channelsQueryKeys.volcAsset(props.channelId),
        })
      }
      setFieldErrors({})
      setTestFeedback(null)
      toast.success(t('Asset library configuration saved'))
    },
    onError: (error: unknown) => {
      handleServerError(error, t('Failed to save asset library configuration'))
    },
  })

  const deleteMutation = useMutation({
    mutationFn: async () => {
      const response = await deleteChannelVolcAsset(props.channelId)
      if (!response.success) {
        throw createServerError(
          response,
          t('Failed to clear asset library configuration')
        )
      }
      return response
    },
    onSuccess: () => {
      setClearConfirmOpen(false)
      hydratedChannelIdRef.current = props.channelId
      isDirtyRef.current = false
      setDraft(EMPTY_VOLC_ASSET_DRAFT)
      setBaselineDraft(EMPTY_VOLC_ASSET_DRAFT)
      setFieldErrors({})
      setTestFeedback(null)
      queryClient.setQueryData(
        channelsQueryKeys.volcAsset(props.channelId),
        normalizeVolcAssetConfig(null)
      )
      toast.success(t('Asset library configuration cleared'))
    },
    onError: (error: unknown) => {
      handleServerError(error, t('Failed to clear asset library configuration'))
    },
  })

  const testMutation = useMutation({
    mutationFn: async (payload: VolcAssetTestRequest) => {
      const response = await testChannelVolcAsset(props.channelId, payload)
      if (!response.success || response.data?.ok === false) {
        const failureMessage = response.data?.message?.trim()
        const localizedFailure = failureMessage
          ? translateServerText(t, failureMessage)
          : undefined
        throw createServerError(
          localizedFailure ? { message: localizedFailure } : response,
          t('Asset library connection test failed')
        )
      }
      return response
    },
    onSuccess: (response) => {
      const latencyMs = extractVolcAssetTestLatencyMs(response)
      const latencyLabel =
        latencyMs !== undefined
          ? t('Response time: {{duration}}', {
              duration: `${formatNumber(latencyMs, locale)} ms`,
            })
          : undefined
      const detailMessage = response.data?.message?.trim()
      const translatedDetail = detailMessage
        ? translateServerText(t, detailMessage)
        : undefined
      const summaryText = translatedDetail
        ? `${t('Asset library connection test succeeded')} - ${translatedDetail}`
        : t('Asset library connection test succeeded')
      setTestFeedback({
        status: 'success',
        message: latencyLabel
          ? `${summaryText} (${latencyLabel})`
          : summaryText,
      })
      const toastDescription = [translatedDetail, latencyLabel]
        .filter(Boolean)
        .join(' · ')
      toast.success(
        t('Asset library connection test succeeded'),
        toastDescription ? { description: toastDescription } : undefined
      )
    },
    onError: (error: unknown) => {
      const message = getServerErrorMessage(
        error,
        t('Asset library connection test failed')
      )
      setTestFeedback({ status: 'error', message })
      handleServerError(error, t('Asset library connection test failed'))
    },
  })

  const isBusy =
    saveMutation.isPending || deleteMutation.isPending || testMutation.isPending

  const onDirtyChange = props.onDirtyChange
  const onBusyChange = props.onBusyChange
  const onDirtyChangeRef = useRef(onDirtyChange)
  const onBusyChangeRef = useRef(onBusyChange)

  useEffect(() => {
    onDirtyChangeRef.current = onDirtyChange
  }, [onDirtyChange])

  useEffect(() => {
    onBusyChangeRef.current = onBusyChange
  }, [onBusyChange])

  useEffect(() => {
    onDirtyChange?.(isDirty)
  }, [isDirty, onDirtyChange])

  useEffect(() => {
    onBusyChange?.(isBusy)
  }, [isBusy, onBusyChange])

  useEffect(() => {
    return () => {
      onDirtyChangeRef.current?.(false)
      onBusyChangeRef.current?.(false)
    }
  }, [])

  function handleInputKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.key === 'Enter') {
      event.preventDefault()
      event.stopPropagation()
    }
  }

  function updateDraftField<K extends keyof VolcAssetDraft>(
    key: K,
    value: VolcAssetDraft[K]
  ) {
    setDraft((prev) => ({ ...prev, [key]: value }))
    setTestFeedback(null)
    const errorKey: keyof VolcAssetFieldErrors | null =
      key === 'base_url' || key === 'access_key_id' || key === 'secret_key'
        ? key
        : null
    if (errorKey) {
      setFieldErrors((prev) => {
        const shouldClearSecret =
          (key === 'base_url' || key === 'access_key_id') &&
          Boolean(prev.secret_key)
        if (!prev[errorKey] && !shouldClearSecret) return prev
        const next = { ...prev }
        delete next[errorKey]
        if (shouldClearSecret) {
          delete next.secret_key
        }
        return next
      })
    }
  }

  function handleSave() {
    const errors = validateVolcAssetDraft(
      draft,
      hasSavedSecretKey,
      requiresSecretOnChange
    )
    if (Object.keys(errors).length > 0) {
      setFieldErrors(errors)
      return
    }
    setFieldErrors({})
    saveMutation.mutate(draft)
  }

  function handleTest() {
    const errors = validateVolcAssetDraft(
      draft,
      hasSavedSecretKey,
      requiresSecretOnChange
    )
    if (Object.keys(errors).length > 0) {
      setFieldErrors(errors)
      return
    }
    setFieldErrors({})
    testMutation.mutate(buildVolcAssetPayload(draft))
  }

  const baseUrlId = `${fieldIdPrefix}-base-url`
  const baseUrlErrorId = `${baseUrlId}-error`
  const accessKeyId = `${fieldIdPrefix}-access-key-id`
  const accessKeyErrorId = `${accessKeyId}-error`
  const secretKeyId = `${fieldIdPrefix}-secret-key`
  const secretKeyErrorId = `${secretKeyId}-error`
  const providerFlavorId = `${fieldIdPrefix}-provider-flavor`
  const projectNameId = `${fieldIdPrefix}-project-name`
  const defaultGroupId = `${fieldIdPrefix}-default-group`

  let secretKeyPlaceholder = t('Enter Secret Key')
  if (requiresSecretOnChange) {
    secretKeyPlaceholder = t('Re-enter Secret Key')
  } else if (hasSavedSecretKey) {
    secretKeyPlaceholder = t('Leave empty to keep existing secret key')
  }

  let secretKeyDescription: string | null = null
  if (requiresSecretOnChange) {
    secretKeyDescription = t(
      'Secret Key must be re-entered when changing Asset Base URL or Access Key ID'
    )
  } else if (hasSavedSecretKey) {
    secretKeyDescription = t(
      'Secret key is never returned in plain text. Leave empty to keep the saved key.'
    )
  }

  let bodyContent
  if (props.disabled) {
    bodyContent = (
      <Alert>
        <AlertCircle aria-hidden='true' />
        <AlertDescription>
          {t(
            'Sensitive channel edit permission is required to view or manage Volcengine Asset Library credentials.'
          )}
        </AlertDescription>
      </Alert>
    )
  } else if (query.isPending) {
    bodyContent = <LoadingState inline size='sm' />
  } else if (query.isError) {
    bodyContent = (
      <ErrorState
        title={t('Failed to load asset library configuration')}
        description={getServerErrorMessage(query.error)}
        onRetry={() => void query.refetch()}
        className='min-h-0 border p-4'
      />
    )
  } else {
    bodyContent = (
      <div className='space-y-4'>
        <div className='flex flex-wrap items-center justify-between gap-2 text-xs'>
          <p className='text-muted-foreground'>
            {t(
              'Stored independently from channel settings for Ark V4 asset proxy and channel affinity.'
            )}
          </p>
          {configured && config && config.updated_time > 0 && (
            <span className='text-muted-foreground tabular-nums'>
              {t('Updated: {{time}}', {
                time: formatTimestampToDate(config.updated_time),
              })}
            </span>
          )}
        </div>

        <FieldGroup className='gap-4'>
          <Field data-invalid={Boolean(fieldErrors.base_url)}>
            <FieldLabel htmlFor={baseUrlId}>
              {t('Asset Base URL')}
              <span className='text-destructive' aria-hidden='true'>
                *
              </span>
            </FieldLabel>
            <Input
              id={baseUrlId}
              type='url'
              autoComplete='off'
              spellCheck={false}
              maxLength={255}
              disabled={isBusy}
              aria-required='true'
              aria-invalid={Boolean(fieldErrors.base_url)}
              aria-describedby={
                fieldErrors.base_url ? baseUrlErrorId : undefined
              }
              placeholder='https://ark.cn-beijing.volcengineapi.com'
              value={draft.base_url}
              onKeyDown={handleInputKeyDown}
              onChange={(e) => updateDraftField('base_url', e.target.value)}
            />
            <FieldDescription>
              {t(
                'HTTPS endpoint for the Volcengine Ark asset API (no credentials, query, or fragment).'
              )}
            </FieldDescription>
            {fieldErrors.base_url && (
              <FieldError id={baseUrlErrorId}>
                {t(fieldErrors.base_url)}
              </FieldError>
            )}
          </Field>

          <div className='grid gap-4 sm:grid-cols-2'>
            <Field data-invalid={Boolean(fieldErrors.access_key_id)}>
              <FieldLabel htmlFor={accessKeyId}>
                {t('Access Key ID')}
                <span className='text-destructive' aria-hidden='true'>
                  *
                </span>
              </FieldLabel>
              <Input
                id={accessKeyId}
                autoComplete='off'
                spellCheck={false}
                maxLength={255}
                disabled={isBusy}
                aria-required='true'
                aria-invalid={Boolean(fieldErrors.access_key_id)}
                aria-describedby={
                  fieldErrors.access_key_id ? accessKeyErrorId : undefined
                }
                placeholder={t('Enter Access Key ID')}
                value={draft.access_key_id}
                onKeyDown={handleInputKeyDown}
                onChange={(e) =>
                  updateDraftField('access_key_id', e.target.value)
                }
              />
              {fieldErrors.access_key_id && (
                <FieldError id={accessKeyErrorId}>
                  {t(fieldErrors.access_key_id)}
                </FieldError>
              )}
            </Field>

            <Field data-invalid={Boolean(fieldErrors.secret_key)}>
              <div className='flex items-center justify-between gap-2'>
                <FieldLabel htmlFor={secretKeyId}>
                  {t('Secret Key')}
                  {secretKeyRequired && (
                    <span className='text-destructive' aria-hidden='true'>
                      *
                    </span>
                  )}
                </FieldLabel>
                {hasSavedSecretKey && (
                  <StatusBadge
                    variant='success'
                    copyable={false}
                    label={t('Saved')}
                  />
                )}
              </div>
              <PasswordInput
                id={secretKeyId}
                autoComplete='new-password'
                spellCheck={false}
                disabled={isBusy}
                aria-required={secretKeyRequired ? 'true' : undefined}
                aria-invalid={Boolean(fieldErrors.secret_key)}
                aria-describedby={
                  fieldErrors.secret_key ? secretKeyErrorId : undefined
                }
                placeholder={secretKeyPlaceholder}
                value={draft.secret_key}
                onKeyDown={handleInputKeyDown}
                onChange={(e) => updateDraftField('secret_key', e.target.value)}
              />
              {secretKeyDescription && (
                <FieldDescription>{secretKeyDescription}</FieldDescription>
              )}
              {fieldErrors.secret_key && (
                <FieldError id={secretKeyErrorId}>
                  {t(fieldErrors.secret_key)}
                </FieldError>
              )}
            </Field>
          </div>

          <div className='grid gap-4 sm:grid-cols-3'>
            <Field>
              <FieldLabel htmlFor={providerFlavorId}>
                {t('Provider Flavor')}
              </FieldLabel>
              <Select
                disabled={isBusy}
                items={flavorItems}
                value={draft.provider_flavor || 'auto'}
                onValueChange={(value) => {
                  const flavor =
                    value === 'volcengine' || value === 'shanhai' ? value : ''
                  updateDraftField('provider_flavor', flavor)
                }}
              >
                <SelectTrigger id={providerFlavorId}>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent alignItemWithTrigger={false}>
                  <SelectGroup>
                    {flavorItems.map((item) => (
                      <SelectItem key={item.value} value={item.value}>
                        {item.label}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </Field>

            <Field>
              <FieldLabel htmlFor={projectNameId}>
                {t('Project Name')}
              </FieldLabel>
              <Input
                id={projectNameId}
                autoComplete='off'
                maxLength={128}
                disabled={isBusy}
                placeholder='default'
                value={draft.project_name}
                onKeyDown={handleInputKeyDown}
                onChange={(e) =>
                  updateDraftField('project_name', e.target.value)
                }
              />
            </Field>

            <Field>
              <FieldLabel htmlFor={defaultGroupId}>
                {t('Default Group')}
              </FieldLabel>
              <Input
                id={defaultGroupId}
                autoComplete='off'
                maxLength={128}
                disabled={isBusy}
                placeholder={t('Optional default group ID')}
                value={draft.default_group}
                onKeyDown={handleInputKeyDown}
                onChange={(e) =>
                  updateDraftField('default_group', e.target.value)
                }
              />
            </Field>
          </div>
        </FieldGroup>

        {testFeedback && (
          <Alert
            variant={
              testFeedback.status === 'error' ? 'destructive' : 'default'
            }
          >
            {testFeedback.status === 'error' ? (
              <AlertCircle aria-hidden='true' />
            ) : (
              <CheckCircle2 className='text-success' aria-hidden='true' />
            )}
            <AlertDescription>{testFeedback.message}</AlertDescription>
          </Alert>
        )}

        <div className='flex flex-wrap items-center justify-between gap-2 pt-1'>
          <div className='flex flex-wrap items-center gap-2'>
            <Button
              type='button'
              size='sm'
              disabled={isBusy}
              onClick={handleSave}
            >
              {saveMutation.isPending ? (
                <Loader2 className='size-4 animate-spin' aria-hidden='true' />
              ) : (
                <Save className='size-4' aria-hidden='true' />
              )}
              {t('Save Asset Config')}
            </Button>

            <Button
              type='button'
              variant='outline'
              size='sm'
              disabled={isBusy}
              onClick={handleTest}
            >
              {testMutation.isPending ? (
                <Loader2 className='size-4 animate-spin' aria-hidden='true' />
              ) : (
                <PlugZap className='size-4' aria-hidden='true' />
              )}
              {t('Test Connection')}
            </Button>
          </div>

          {configured && (
            <Button
              type='button'
              variant='outline'
              size='sm'
              disabled={isBusy}
              className='text-destructive hover:text-destructive'
              onClick={() => setClearConfirmOpen(true)}
            >
              <Trash2 className='size-4' aria-hidden='true' />
              {t('Clear')}
            </Button>
          )}
        </div>
      </div>
    )
  }

  return (
    <Collapsible open={open} onOpenChange={setOpen}>
      <div
        data-slot='volc-asset-panel'
        role='group'
        aria-label={t('Volcengine Asset Library')}
        className='border-border/60 rounded-lg border transition-colors'
      >
        <div className='flex items-center justify-between gap-2 p-3'>
          <CollapsibleTrigger
            render={
              <Button
                type='button'
                variant='ghost'
                className='h-auto min-w-0 flex-1 justify-start gap-2.5 px-1 py-0.5 text-left whitespace-normal'
              />
            }
          >
            <IconBadge tone='info' size='sm'>
              <FolderArchive className='size-4' aria-hidden='true' />
            </IconBadge>
            <span className='min-w-0 flex-1 text-sm font-semibold tracking-tight'>
              {t('Volcengine Asset Library')}
            </span>
            {!props.disabled && isDirty && (
              <StatusBadge
                variant='warning'
                copyable={false}
                label={t('Unsaved')}
              />
            )}
            {!props.disabled && query.data && (
              <StatusBadge
                variant={configured ? 'success' : 'neutral'}
                copyable={false}
                label={configured ? t('Configured') : t('Not configured')}
              />
            )}
            {open ? (
              <ChevronUp
                className='text-muted-foreground size-4 shrink-0'
                aria-hidden='true'
              />
            ) : (
              <ChevronDown
                className='text-muted-foreground size-4 shrink-0'
                aria-hidden='true'
              />
            )}
          </CollapsibleTrigger>
        </div>

        <CollapsibleContent>
          <div className='border-t p-4'>{bodyContent}</div>
        </CollapsibleContent>
      </div>

      <ConfirmDialog
        open={clearConfirmOpen}
        onOpenChange={setClearConfirmOpen}
        destructive
        title={t('Clear Asset Library Configuration')}
        desc={
          <>
            {t(
              'Are you sure you want to remove the Volcengine Asset Library credentials for this channel? This action cannot be undone.'
            )}{' '}
            {t(
              'Remote assets and local bindings will remain. Restore credentials to regain access, or explicitly remove orphaned bindings.'
            )}
          </>
        }
        confirmText={t('Clear')}
        isLoading={deleteMutation.isPending}
        handleConfirm={() => {
          deleteMutation.mutate()
        }}
      />
    </Collapsible>
  )
}
