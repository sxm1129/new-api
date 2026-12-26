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
import { ChevronLeft, ChevronRight, X } from 'lucide-react'
import * as React from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'
import { Textarea } from '@/components/ui/textarea'
import type {
  CatalogStatus,
  CatalogVisibility,
} from '@/features/maas-catalog/types'
import type {
  MaaSOperation,
  OperationScenario,
} from '@/features/maas-tenant/types'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'

import {
  parseOperationScenarios,
  type AdminCatalogModel,
  type AdminEndpointBinding,
  type AdminModelProduct,
  type AdminModelRevision,
  type BindingStatus,
} from './api'
import {
  COMMON_PROTOCOLS,
  formatJsonString,
  isCommonProtocol,
  STANDARD_OPERATIONS,
  validateJsonObject,
} from './helpers'
import {
  resolvePublishedPriceRevisionId,
  type AdminPriceRevision,
} from './p2-api'

export interface TablePaginationProps {
  page: number
  pageSize: number
  total: number
  onPageChange: (nextPage: number) => void
  testId?: string
}

export function TablePagination(props: TablePaginationProps) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const totalPages = Math.max(1, Math.ceil(props.total / props.pageSize))

  if (totalPages <= 1) {
    return null
  }

  return (
    <div
      className='mt-3 flex items-center justify-between gap-2'
      data-testid={props.testId}
    >
      <span className='text-muted-foreground text-xs'>
        {t('Page {{page}} of {{totalPages}} ({{total}} items)', {
          page: formatNumber(props.page, locale),
          totalPages: formatNumber(totalPages, locale),
          total: formatNumber(props.total, locale),
        })}
      </span>
      <div className='flex items-center gap-1.5'>
        <Button
          type='button'
          size='sm'
          variant='outline'
          disabled={props.page <= 1}
          onClick={() => props.onPageChange(Math.max(1, props.page - 1))}
        >
          <ChevronLeft className='mr-1 size-3.5' aria-hidden='true' />
          {t('Previous')}
        </Button>
        <Button
          type='button'
          size='sm'
          variant='outline'
          disabled={props.page >= totalPages}
          onClick={() =>
            props.onPageChange(Math.min(totalPages, props.page + 1))
          }
        >
          {t('Next')}
          <ChevronRight className='ml-1 size-3.5' aria-hidden='true' />
        </Button>
      </div>
    </div>
  )
}

export interface ProtocolFieldProps {
  idPrefix: string
  value: string
  disabled?: boolean
  onChange: (protocol: string) => void
}

export function ProtocolField(props: ProtocolFieldProps) {
  const { t } = useTranslation()
  const [useCustom, setUseCustom] = React.useState(
    () => Boolean(props.value) && !isCommonProtocol(props.value)
  )

  React.useEffect(() => {
    if (props.value && !isCommonProtocol(props.value)) {
      setUseCustom(true)
    } else if (isCommonProtocol(props.value)) {
      setUseCustom(false)
    }
  }, [props.value])

  const selectValue = useCustom ? 'custom' : props.value || 'openai'

  return (
    <div className='flex flex-col gap-2'>
      <div className='flex flex-col gap-1.5'>
        <Label htmlFor={`${props.idPrefix}-protocol`}>{t('Protocol')}</Label>
        <NativeSelect
          id={`${props.idPrefix}-protocol`}
          aria-label={t('Protocol')}
          className='w-full'
          value={selectValue}
          disabled={props.disabled}
          onChange={(event) => {
            const next = event.target.value
            if (next === 'custom') {
              setUseCustom(true)
              if (isCommonProtocol(props.value)) {
                props.onChange('')
              }
            } else {
              setUseCustom(false)
              props.onChange(next)
            }
          }}
        >
          {COMMON_PROTOCOLS.map((proto) => (
            <NativeSelectOption key={proto} value={proto}>
              {proto}
            </NativeSelectOption>
          ))}
          <NativeSelectOption value='custom'>{t('Custom')}</NativeSelectOption>
        </NativeSelect>
      </div>
      {useCustom && (
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor={`${props.idPrefix}-protocol-custom`}>
            {t('Custom Protocol')}
          </Label>
          <Input
            id={`${props.idPrefix}-protocol-custom`}
            value={props.value}
            disabled={props.disabled}
            onChange={(event) => props.onChange(event.target.value)}
            placeholder={t('e.g. bedrock-converse')}
            required={!props.disabled}
          />
        </div>
      )}
    </div>
  )
}

export interface OperationScenariosEditorProps {
  idPrefix: string
  scenarios: OperationScenario[]
  disabled?: boolean
  onChange: React.Dispatch<React.SetStateAction<OperationScenario[]>>
  testId?: string
}

export function OperationScenariosEditor(props: OperationScenariosEditorProps) {
  const { t } = useTranslation()
  const [customOp, setCustomOp] = React.useState<MaaSOperation>('chat')
  const [customScenario, setCustomScenario] = React.useState('')

  const handleToggleDefault = (operation: MaaSOperation, checked: boolean) => {
    props.onChange((prev) => {
      const exists = prev.some(
        (sc) => sc.operation === operation && sc.scenario === 'default'
      )
      if (checked) {
        return exists ? prev : [...prev, { operation, scenario: 'default' }]
      }
      return prev.filter(
        (sc) => !(sc.operation === operation && sc.scenario === 'default')
      )
    })
  }

  const handleAddCustom = () => {
    const trimmed = customScenario.trim()
    if (!trimmed) return
    props.onChange((prev) => {
      const exists = prev.some(
        (sc) => sc.operation === customOp && sc.scenario === trimmed
      )
      if (exists) return prev
      return [...prev, { operation: customOp, scenario: trimmed }]
    })
    setCustomScenario('')
  }

  const handleRemove = (target: OperationScenario) => {
    props.onChange((prev) =>
      prev.filter(
        (sc) =>
          !(
            sc.operation === target.operation && sc.scenario === target.scenario
          )
      )
    )
  }

  return (
    <div className='flex flex-col gap-2'>
      <Label>{t('Operation Scenarios')}</Label>
      <div className='flex flex-wrap gap-3 rounded-md border p-3'>
        {STANDARD_OPERATIONS.map((op) => {
          const inputId = `${props.idPrefix}-op-${op}`
          const checked = props.scenarios.some(
            (sc) => sc.operation === op && sc.scenario === 'default'
          )
          return (
            <label
              key={op}
              htmlFor={inputId}
              className={`inline-flex items-center gap-1.5 text-xs ${props.disabled ? 'cursor-not-allowed opacity-60' : 'cursor-pointer'}`}
            >
              <Checkbox
                id={inputId}
                checked={checked}
                disabled={props.disabled}
                onCheckedChange={(next) => {
                  if (props.disabled) return
                  handleToggleDefault(op, Boolean(next))
                }}
              />
              <span>{`${op}:default`}</span>
            </label>
          )
        })}
      </div>
      <div className='flex flex-wrap items-end gap-2'>
        <div className='flex min-w-[140px] flex-1 flex-col gap-1'>
          <Label htmlFor={`${props.idPrefix}-custom-op`}>
            {t('Operation')}
          </Label>
          <NativeSelect
            id={`${props.idPrefix}-custom-op`}
            aria-label={t('Operation')}
            className='w-full'
            value={customOp}
            disabled={props.disabled}
            onChange={(event) =>
              setCustomOp(event.target.value as MaaSOperation)
            }
          >
            {STANDARD_OPERATIONS.map((op) => (
              <NativeSelectOption key={op} value={op}>
                {op}
              </NativeSelectOption>
            ))}
          </NativeSelect>
        </div>
        <div className='flex min-w-[140px] flex-1 flex-col gap-1'>
          <Label htmlFor={`${props.idPrefix}-custom-scenario`}>
            {t('Scenario')}
          </Label>
          <Input
            id={`${props.idPrefix}-custom-scenario`}
            value={customScenario}
            disabled={props.disabled}
            onChange={(event) => setCustomScenario(event.target.value)}
            placeholder={t('e.g. streaming')}
          />
        </div>
        <Button
          type='button'
          size='sm'
          variant='outline'
          disabled={props.disabled || !customScenario.trim()}
          onClick={handleAddCustom}
        >
          {t('Add Scenario')}
        </Button>
      </div>
      {props.scenarios.length > 0 && (
        <div className='flex flex-wrap gap-1.5' data-testid={props.testId}>
          {props.scenarios.map((sc) => {
            const label = `${sc.operation}:${sc.scenario}`
            return (
              <Badge
                key={label}
                variant='secondary'
                className='inline-flex items-center gap-1'
              >
                <span>{label}</span>
                {!props.disabled && (
                  <button
                    type='button'
                    className='hover:text-foreground text-muted-foreground rounded-sm p-0.5'
                    aria-label={t('Remove scenario {{scenario}}', {
                      scenario: label,
                    })}
                    onClick={() => handleRemove(sc)}
                  >
                    <X className='size-3' aria-hidden='true' />
                  </button>
                )}
              </Badge>
            )
          })}
        </div>
      )}
    </div>
  )
}

export interface EditProductDialogProps {
  product: AdminModelProduct | null
  isPending: boolean
  onClose: () => void
  onSubmit: (input: {
    product: AdminModelProduct
    name: string
    developer_key: string
    description: string
    status: CatalogStatus
  }) => void
}

export function EditProductDialog(props: EditProductDialogProps) {
  const { t } = useTranslation()
  const [name, setName] = React.useState('')
  const [developerKey, setDeveloperKey] = React.useState('')
  const [description, setDescription] = React.useState('')
  const [status, setStatus] = React.useState<CatalogStatus>('active')

  React.useEffect(() => {
    if (props.product) {
      setName(props.product.name)
      setDeveloperKey(props.product.developer_key)
      setDescription(props.product.description ?? '')
      setStatus(props.product.status)
    }
  }, [props.product])

  return (
    <Dialog
      open={props.product !== null}
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
      title={t('Edit Product')}
      description={
        props.product
          ? t('Update metadata and status for {{key}}.', {
              key: props.product.product_key,
            })
          : undefined
      }
    >
      <form
        className='flex flex-col gap-4'
        onSubmit={(event) => {
          event.preventDefault()
          if (!props.product) return
          const trimmedName = name.trim()
          const trimmedDeveloper = developerKey.trim()
          if (!trimmedName || !trimmedDeveloper) return
          props.onSubmit({
            product: props.product,
            name: trimmedName,
            developer_key: trimmedDeveloper,
            description: description.trim(),
            status,
          })
        }}
      >
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-product-name'>{t('Name')}</Label>
          <Input
            id='maas-edit-product-name'
            value={name}
            onChange={(event) => setName(event.target.value)}
            required
          />
        </div>
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-product-developer'>
            {t('Developer Key')}
          </Label>
          <Input
            id='maas-edit-product-developer'
            value={developerKey}
            onChange={(event) => setDeveloperKey(event.target.value)}
            required
          />
        </div>
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-product-description'>
            {t('Description')}
          </Label>
          <Textarea
            id='maas-edit-product-description'
            value={description}
            onChange={(event) => setDescription(event.target.value)}
          />
        </div>
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-product-status'>{t('Status')}</Label>
          <NativeSelect
            id='maas-edit-product-status'
            aria-label={t('Status')}
            className='w-full'
            value={status}
            onChange={(event) => setStatus(event.target.value as CatalogStatus)}
          >
            <NativeSelectOption value='active'>
              {t('Active')}
            </NativeSelectOption>
            <NativeSelectOption value='disabled'>
              {t('Disabled')}
            </NativeSelectOption>
            <NativeSelectOption value='archived'>
              {t('Archived')}
            </NativeSelectOption>
          </NativeSelect>
        </div>
        <div className='flex justify-end gap-2 pt-2'>
          <Button type='button' variant='outline' onClick={props.onClose}>
            {t('Cancel')}
          </Button>
          <Button
            type='submit'
            disabled={props.isPending || !name.trim() || !developerKey.trim()}
          >
            {t('Save Changes')}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}

export interface EditCatalogModelDialogProps {
  model: AdminCatalogModel | null
  isPending: boolean
  onClose: () => void
  onSubmit: (input: {
    model: AdminCatalogModel
    visibility: CatalogVisibility
    status: CatalogStatus
  }) => void
}

export function EditCatalogModelDialog(props: EditCatalogModelDialogProps) {
  const { t } = useTranslation()
  const [visibility, setVisibility] =
    React.useState<CatalogVisibility>('private')
  const [status, setStatus] = React.useState<CatalogStatus>('active')

  React.useEffect(() => {
    if (props.model) {
      setVisibility(props.model.visibility)
      setStatus(props.model.status)
    }
  }, [props.model])

  return (
    <Dialog
      open={props.model !== null}
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
      title={t('Edit Catalog Model')}
      description={
        props.model
          ? t('Update visibility and lifecycle status for {{model}}.', {
              model: props.model.public_model_id,
            })
          : undefined
      }
    >
      <form
        className='flex flex-col gap-4'
        onSubmit={(event) => {
          event.preventDefault()
          if (!props.model) return
          props.onSubmit({
            model: props.model,
            visibility,
            status,
          })
        }}
      >
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-model-visibility'>{t('Visibility')}</Label>
          <NativeSelect
            id='maas-edit-model-visibility'
            aria-label={t('Visibility')}
            className='w-full'
            value={visibility}
            onChange={(event) =>
              setVisibility(event.target.value as CatalogVisibility)
            }
          >
            <NativeSelectOption value='private'>
              {t('Private')}
            </NativeSelectOption>
            <NativeSelectOption value='unlisted'>
              {t('Unlisted')}
            </NativeSelectOption>
            <NativeSelectOption value='public'>
              {t('Public')}
            </NativeSelectOption>
          </NativeSelect>
        </div>
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-model-status'>{t('Status')}</Label>
          <NativeSelect
            id='maas-edit-model-status'
            aria-label={t('Status')}
            className='w-full'
            value={status}
            onChange={(event) => setStatus(event.target.value as CatalogStatus)}
          >
            <NativeSelectOption value='active'>
              {t('Active')}
            </NativeSelectOption>
            <NativeSelectOption value='disabled'>
              {t('Disabled')}
            </NativeSelectOption>
            <NativeSelectOption value='archived'>
              {t('Archived')}
            </NativeSelectOption>
          </NativeSelect>
        </div>
        <div className='flex justify-end gap-2 pt-2'>
          <Button type='button' variant='outline' onClick={props.onClose}>
            {t('Cancel')}
          </Button>
          <Button type='submit' disabled={props.isPending}>
            {t('Save Changes')}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}

export interface EditRevisionSchemaDialogProps {
  revision: AdminModelRevision | null
  salePriceRevisions?: AdminPriceRevision[]
  canWrite: boolean
  canWriteBilling?: boolean
  isPending: boolean
  onClose: () => void
  onSubmit: (input: {
    revision: AdminModelRevision
    capability_schema?: string
    sale_price_revision_id?: number
  }) => void
}

export function EditRevisionSchemaDialog(props: EditRevisionSchemaDialogProps) {
  const { t } = useTranslation()
  const [schemaText, setSchemaText] = React.useState('')
  const [schemaError, setSchemaError] = React.useState<string | null>(null)
  const [salePriceRevisionIdText, setSalePriceRevisionIdText] =
    React.useState('0')
  const [manualSalePricePublicId, setManualSalePricePublicId] =
    React.useState('')
  const [salePriceError, setSalePriceError] = React.useState<string | null>(
    null
  )
  const [isResolvingSalePrice, setIsResolvingSalePrice] = React.useState(false)

  const canWriteBilling = props.canWriteBilling ?? false
  const canEditSchema = props.revision?.lifecycle === 'draft' && props.canWrite
  const canEditPricing =
    (props.revision?.lifecycle === 'draft' ||
      props.revision?.lifecycle === 'validated') &&
    canWriteBilling

  React.useEffect(() => {
    setIsResolvingSalePrice(false)
    if (props.revision) {
      setSchemaText(formatJsonString(props.revision.capability_schema))
      setSalePriceRevisionIdText(
        props.revision.sale_price_revision_id &&
          props.revision.sale_price_revision_id > 0
          ? String(props.revision.sale_price_revision_id)
          : '0'
      )
      setManualSalePricePublicId('')
      setSalePriceError(null)
      setSchemaError(null)
    }
  }, [props.revision])

  const salePriceResolveControllerRef = React.useRef<AbortController | null>(
    null
  )
  React.useEffect(() => {
    return () => {
      salePriceResolveControllerRef.current?.abort()
      salePriceResolveControllerRef.current = null
      setIsResolvingSalePrice(false)
    }
  }, [props.revision])

  const saleOptions = props.salePriceRevisions ?? []
  const currentSalePriceId = props.revision?.sale_price_revision_id ?? 0
  const hasCurrentSaleOption =
    currentSalePriceId > 0 &&
    saleOptions.some((rev) => rev.id === currentSalePriceId)

  let dialogTitle = t('View Capability Schema')
  if (canEditSchema) {
    dialogTitle = t('Edit Capability Schema')
  } else if (canEditPricing) {
    dialogTitle = t('Edit Revision Pricing')
  }

  let description: string | undefined
  if (props.revision) {
    if (canEditSchema) {
      description = t(
        'Edit the JSON capability schema for draft revision {{rev}}.',
        { rev: props.revision.revision }
      )
    } else if (canEditPricing) {
      description =
        props.revision.lifecycle === 'draft'
          ? t(
              'Update sale price revision for draft revision {{rev}}. Capability schema is read-only.',
              { rev: props.revision.revision }
            )
          : t(
              'Update sale price revision for validated revision {{rev}}. Capability schema is read-only.',
              { rev: props.revision.revision }
            )
    } else {
      description = t('Read-only capability schema for revision {{rev}}.', {
        rev: props.revision.revision,
      })
    }
  }

  return (
    <Dialog
      open={props.revision !== null}
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
      title={dialogTitle}
      description={description}
    >
      <form
        className='flex flex-col gap-4'
        onSubmit={(event) => {
          event.preventDefault()
          if (!props.revision || (!canEditSchema && !canEditPricing)) return
          const revisionSnapshot = props.revision
          const trimmedManualSale = manualSalePricePublicId.trim()

          const finalizeSubmit = (parsedSalePriceId: number) => {
            if (!Number.isInteger(parsedSalePriceId) || parsedSalePriceId < 0) {
              return
            }
            if (!canEditSchema) {
              setSchemaError(null)
              setSalePriceError(null)
              props.onSubmit({
                revision: revisionSnapshot,
                sale_price_revision_id: parsedSalePriceId,
              })
              return
            }
            const trimmed = schemaText.trim()
            if (!trimmed) return
            const result = validateJsonObject(trimmed)
            if (!result.ok) {
              setSchemaError(
                result.reason === 'not_object'
                  ? t('Capability schema must be a valid JSON object')
                  : t('Capability schema must be valid JSON')
              )
              return
            }
            const currentSaleId = revisionSnapshot.sale_price_revision_id ?? 0
            const shouldSendSalePrice =
              canEditPricing && parsedSalePriceId !== currentSaleId
            setSchemaError(null)
            setSalePriceError(null)
            props.onSubmit({
              revision: revisionSnapshot,
              capability_schema: trimmed,
              ...(shouldSendSalePrice
                ? { sale_price_revision_id: parsedSalePriceId }
                : {}),
            })
          }

          if (canEditPricing && trimmedManualSale !== '') {
            salePriceResolveControllerRef.current?.abort()
            const controller = new AbortController()
            salePriceResolveControllerRef.current = controller
            setIsResolvingSalePrice(true)
            void resolvePublishedPriceRevisionId(
              trimmedManualSale,
              'sale',
              'model_revision',
              saleOptions,
              controller.signal
            )
              .then((resolvedId) => {
                if (controller.signal.aborted) return
                if (resolvedId === null) {
                  setSalePriceError(t('Published price revision not found'))
                  return
                }
                finalizeSubmit(resolvedId)
              })
              .catch(() => {
                if (controller.signal.aborted) return
                setSalePriceError(t('Published price revision not found'))
              })
              .finally(() => {
                if (salePriceResolveControllerRef.current === controller) {
                  salePriceResolveControllerRef.current = null
                  setIsResolvingSalePrice(false)
                }
              })
            return
          }

          const trimmedSalePriceId = salePriceRevisionIdText.trim()
          const parsedSalePriceId =
            trimmedSalePriceId === '' ? 0 : Number(trimmedSalePriceId)
          finalizeSubmit(parsedSalePriceId)
        }}
      >
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-revision-sale-price-id'>
            {t('Sale Price Revision ID')}
          </Label>
          <NativeSelect
            id='maas-edit-revision-sale-price-id'
            aria-label={t('Sale Price Revision ID')}
            className='w-full'
            value={salePriceRevisionIdText}
            disabled={!canEditPricing}
            onChange={(event) => {
              setSalePriceRevisionIdText(event.target.value)
              setManualSalePricePublicId('')
              if (salePriceError) setSalePriceError(null)
            }}
          >
            <NativeSelectOption value='0'>{t('None (0)')}</NativeSelectOption>
            {currentSalePriceId > 0 && !hasCurrentSaleOption && (
              <NativeSelectOption value={String(currentSalePriceId)}>
                {`#${currentSalePriceId}`}
              </NativeSelectOption>
            )}
            {saleOptions.map((rev) => (
              <NativeSelectOption key={rev.id} value={String(rev.id)}>
                {`#${rev.id} · ${rev.public_id} · ${rev.revision}`}
              </NativeSelectOption>
            ))}
          </NativeSelect>
        </div>
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-revision-sale-price-public-id'>
            {t('Sale Price Revision Public ID (Optional)')}
          </Label>
          <Input
            id='maas-edit-revision-sale-price-public-id'
            value={manualSalePricePublicId}
            disabled={!canEditPricing}
            onChange={(event) => {
              setManualSalePricePublicId(event.target.value)
              if (salePriceError) setSalePriceError(null)
            }}
            placeholder={t('e.g. prc_... or numeric ID for #101+')}
          />
          {salePriceError && (
            <p className='text-destructive text-xs' role='alert'>
              {salePriceError}
            </p>
          )}
        </div>
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-revision-schema'>
            {t('Capability Schema (JSON)')}
          </Label>
          <Textarea
            id='maas-edit-revision-schema'
            className='min-h-[240px] font-mono text-xs'
            value={schemaText}
            readOnly={!canEditSchema}
            onChange={(event) => {
              setSchemaText(event.target.value)
              if (schemaError) setSchemaError(null)
            }}
            required={canEditSchema}
          />
          {schemaError && (
            <p className='text-destructive text-xs'>{schemaError}</p>
          )}
        </div>
        <div className='flex justify-end gap-2 pt-2'>
          <Button type='button' variant='outline' onClick={props.onClose}>
            {canEditSchema || canEditPricing ? t('Cancel') : t('Close')}
          </Button>
          {(canEditSchema || canEditPricing) && (
            <Button
              type='submit'
              disabled={
                props.isPending ||
                isResolvingSalePrice ||
                (canEditSchema && !schemaText.trim())
              }
            >
              {canEditSchema ? t('Save Schema') : t('Save Changes')}
            </Button>
          )}
        </div>
      </form>
    </Dialog>
  )
}

export interface EditBindingDialogProps {
  binding: AdminEndpointBinding | null
  costPriceRevisions?: AdminPriceRevision[]
  canWrite?: boolean
  canWriteBilling?: boolean
  canPublish?: boolean
  isPending: boolean
  onClose: () => void
  onSubmit: (input: {
    binding: AdminEndpointBinding
    upstream_model?: string
    protocol?: string
    status?: BindingStatus
    operation_scenarios?: OperationScenario[]
    execution_config?: Record<string, unknown>
    cost_price_revision_id?: number
    subsidy_approved?: number
    max_cost_per_operation?: number
  }) => void
}

export function EditBindingDialog(props: EditBindingDialogProps) {
  const { t } = useTranslation()
  const canWriteCatalog = props.canWrite ?? false
  const canWriteBilling = props.canWriteBilling ?? false
  const canPublish = props.canPublish ?? false
  const [upstreamModel, setUpstreamModel] = React.useState('')
  const [protocol, setProtocol] = React.useState('openai')
  const [status, setStatus] = React.useState<BindingStatus>('active')
  const [scenarios, setScenarios] = React.useState<OperationScenario[]>([])
  const [executionConfigText, setExecutionConfigText] = React.useState('')
  const [executionConfigError, setExecutionConfigError] = React.useState<
    string | null
  >(null)
  const [costPriceRevisionIdText, setCostPriceRevisionIdText] =
    React.useState('0')
  const [manualCostPricePublicId, setManualCostPricePublicId] =
    React.useState('')
  const [costPriceError, setCostPriceError] = React.useState<string | null>(
    null
  )
  const [isResolvingCostPrice, setIsResolvingCostPrice] = React.useState(false)
  const [maxCostPerOpText, setMaxCostPerOpText] = React.useState('')
  const [subsidyApproved, setSubsidyApproved] = React.useState(false)
  const [subsidyTouched, setSubsidyTouched] = React.useState(false)

  React.useEffect(() => {
    setIsResolvingCostPrice(false)
    if (props.binding) {
      setUpstreamModel(props.binding.upstream_model)
      setProtocol(props.binding.protocol)
      setStatus(props.binding.status)
      setScenarios(parseOperationScenarios(props.binding.operation_scenarios))
      setExecutionConfigText('')
      setExecutionConfigError(null)
      setCostPriceRevisionIdText(
        props.binding.cost_price_revision_id &&
          props.binding.cost_price_revision_id > 0
          ? String(props.binding.cost_price_revision_id)
          : '0'
      )
      setManualCostPricePublicId('')
      setCostPriceError(null)
      setMaxCostPerOpText(
        props.binding.max_cost_per_operation &&
          props.binding.max_cost_per_operation > 0
          ? String(props.binding.max_cost_per_operation)
          : ''
      )
      setSubsidyApproved(props.binding.subsidy_approved === 1)
      setSubsidyTouched(false)
    }
  }, [props.binding])

  const costPriceResolveControllerRef = React.useRef<AbortController | null>(
    null
  )
  React.useEffect(() => {
    return () => {
      costPriceResolveControllerRef.current?.abort()
      costPriceResolveControllerRef.current = null
      setIsResolvingCostPrice(false)
    }
  }, [props.binding])

  const costOptions = props.costPriceRevisions ?? []
  const currentCostPriceId = props.binding?.cost_price_revision_id ?? 0
  const hasCurrentCostOption =
    currentCostPriceId > 0 &&
    costOptions.some((rev) => rev.id === currentCostPriceId)

  let dialogDescription: string | undefined
  if (props.binding) {
    dialogDescription = canWriteCatalog
      ? t('Update upstream routing and status for channel #{{channelId}}.', {
          channelId: props.binding.channel_id,
        })
      : t(
          'Update billing pricing and subsidy settings for channel #{{channelId}}. Routing fields are read-only.',
          {
            channelId: props.binding.channel_id,
          }
        )
  }

  return (
    <Dialog
      open={props.binding !== null}
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
      title={t('Edit Endpoint Binding')}
      description={dialogDescription}
    >
      <form
        className='flex flex-col gap-4'
        onSubmit={(event) => {
          event.preventDefault()
          if (!props.binding) return
          if (!canWriteCatalog && !canWriteBilling && !canPublish) return
          const bindingSnapshot = props.binding

          let trimmedUpstream: string | undefined
          let trimmedProtocol: string | undefined
          let executionConfig: Record<string, unknown> | undefined
          if (canWriteCatalog) {
            trimmedUpstream = upstreamModel.trim()
            trimmedProtocol = protocol.trim()
            if (
              !trimmedUpstream ||
              !trimmedProtocol ||
              scenarios.length === 0
            ) {
              return
            }
            const trimmedExecConfig = executionConfigText.trim()
            if (trimmedExecConfig) {
              const result = validateJsonObject(trimmedExecConfig)
              if (!result.ok) {
                setExecutionConfigError(
                  result.reason === 'not_object'
                    ? t('Execution config must be a valid JSON object')
                    : t('Execution config must be valid JSON')
                )
                return
              }
              executionConfig = result.value
            }
          }

          let maxCostPerOp: number | undefined
          if (canWriteBilling) {
            const currentMaxCost = bindingSnapshot.max_cost_per_operation ?? 0
            const trimmedMaxCost = maxCostPerOpText.trim()
            if (trimmedMaxCost !== '') {
              const parsedMaxCost = Number(trimmedMaxCost)
              if (!Number.isInteger(parsedMaxCost) || parsedMaxCost < 0) {
                return
              }
              if (parsedMaxCost !== currentMaxCost) {
                maxCostPerOp = parsedMaxCost
              }
            } else if (currentMaxCost > 0) {
              maxCostPerOp = 0
            }
          }

          const finalizeBindingSubmit = (parsedCostPriceId?: number) => {
            let costPriceRevisionId: number | undefined
            if (canWriteBilling && parsedCostPriceId !== undefined) {
              if (
                !Number.isInteger(parsedCostPriceId) ||
                parsedCostPriceId < 0
              ) {
                return
              }
              if (
                parsedCostPriceId !==
                (bindingSnapshot.cost_price_revision_id ?? 0)
              ) {
                costPriceRevisionId = parsedCostPriceId
              }
            }
            const shouldSendSubsidy = canPublish && subsidyTouched
            setExecutionConfigError(null)
            setCostPriceError(null)
            props.onSubmit({
              binding: bindingSnapshot,
              ...(canWriteCatalog
                ? {
                    upstream_model: trimmedUpstream,
                    protocol: trimmedProtocol,
                    status,
                    operation_scenarios: scenarios,
                    execution_config: executionConfig,
                  }
                : {}),
              ...(costPriceRevisionId !== undefined
                ? { cost_price_revision_id: costPriceRevisionId }
                : {}),
              ...(maxCostPerOp !== undefined
                ? { max_cost_per_operation: maxCostPerOp }
                : {}),
              ...(shouldSendSubsidy
                ? { subsidy_approved: subsidyApproved ? 1 : 0 }
                : {}),
            })
          }

          const trimmedManualCost = manualCostPricePublicId.trim()
          if (canWriteBilling && trimmedManualCost !== '') {
            costPriceResolveControllerRef.current?.abort()
            const controller = new AbortController()
            costPriceResolveControllerRef.current = controller
            setIsResolvingCostPrice(true)
            void resolvePublishedPriceRevisionId(
              trimmedManualCost,
              'cost',
              'endpoint_binding',
              costOptions,
              controller.signal
            )
              .then((resolvedId) => {
                if (controller.signal.aborted) return
                if (resolvedId === null) {
                  setCostPriceError(t('Published price revision not found'))
                  return
                }
                finalizeBindingSubmit(resolvedId)
              })
              .catch(() => {
                if (controller.signal.aborted) return
                setCostPriceError(t('Published price revision not found'))
              })
              .finally(() => {
                if (costPriceResolveControllerRef.current === controller) {
                  costPriceResolveControllerRef.current = null
                  setIsResolvingCostPrice(false)
                }
              })
            return
          }

          if (canWriteBilling) {
            const trimmedCostPriceId = costPriceRevisionIdText.trim()
            const parsedCostPriceId =
              trimmedCostPriceId === '' ? 0 : Number(trimmedCostPriceId)
            finalizeBindingSubmit(parsedCostPriceId)
            return
          }
          finalizeBindingSubmit()
        }}
      >
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-binding-upstream-model'>
            {t('Upstream Model')}
          </Label>
          <Input
            id='maas-edit-binding-upstream-model'
            value={upstreamModel}
            disabled={!canWriteCatalog}
            onChange={(event) => setUpstreamModel(event.target.value)}
            required={canWriteCatalog}
          />
        </div>
        <ProtocolField
          idPrefix='maas-edit-binding'
          value={protocol}
          disabled={!canWriteCatalog}
          onChange={setProtocol}
        />
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-binding-status'>{t('Status')}</Label>
          <NativeSelect
            id='maas-edit-binding-status'
            aria-label={t('Status')}
            className='w-full'
            value={status}
            disabled={!canWriteCatalog}
            onChange={(event) => setStatus(event.target.value as BindingStatus)}
          >
            <NativeSelectOption value='active'>
              {t('Active')}
            </NativeSelectOption>
            <NativeSelectOption value='disabled'>
              {t('Disabled')}
            </NativeSelectOption>
          </NativeSelect>
        </div>
        <OperationScenariosEditor
          idPrefix='maas-edit-binding'
          scenarios={scenarios}
          disabled={!canWriteCatalog}
          onChange={setScenarios}
          testId='maas-edit-binding-selected-scenarios'
        />
        <div className='grid gap-3 sm:grid-cols-2'>
          <div className='flex flex-col gap-1.5'>
            <Label htmlFor='maas-edit-binding-cost-price-id'>
              {t('Cost Price Revision ID')}
            </Label>
            <NativeSelect
              id='maas-edit-binding-cost-price-id'
              aria-label={t('Cost Price Revision ID')}
              className='w-full'
              value={costPriceRevisionIdText}
              disabled={!canWriteBilling}
              onChange={(event) => {
                setCostPriceRevisionIdText(event.target.value)
                setManualCostPricePublicId('')
                if (costPriceError) setCostPriceError(null)
              }}
            >
              <NativeSelectOption value='0'>{t('None (0)')}</NativeSelectOption>
              {currentCostPriceId > 0 && !hasCurrentCostOption && (
                <NativeSelectOption value={String(currentCostPriceId)}>
                  {`#${currentCostPriceId}`}
                </NativeSelectOption>
              )}
              {costOptions.map((rev) => (
                <NativeSelectOption key={rev.id} value={String(rev.id)}>
                  {`#${rev.id} · ${rev.public_id} · ${rev.revision}`}
                </NativeSelectOption>
              ))}
            </NativeSelect>
          </div>
          <div className='flex flex-col gap-1.5'>
            <Label htmlFor='maas-edit-binding-max-cost'>
              {t('Max Cost Per Operation (Quota)')}
            </Label>
            <Input
              id='maas-edit-binding-max-cost'
              type='number'
              min={0}
              step={1}
              value={maxCostPerOpText}
              disabled={!canWriteBilling}
              onChange={(event) => setMaxCostPerOpText(event.target.value)}
              placeholder={t('Optional per-operation quota ceiling')}
            />
          </div>
        </div>
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-binding-cost-price-public-id'>
            {t('Cost Price Revision Public ID (Optional)')}
          </Label>
          <Input
            id='maas-edit-binding-cost-price-public-id'
            value={manualCostPricePublicId}
            disabled={!canWriteBilling}
            onChange={(event) => {
              setManualCostPricePublicId(event.target.value)
              if (costPriceError) setCostPriceError(null)
            }}
            placeholder={t('e.g. prc_... or numeric ID for #101+')}
          />
          {costPriceError && (
            <p className='text-destructive text-xs' role='alert'>
              {costPriceError}
            </p>
          )}
        </div>
        <label
          htmlFor='maas-edit-binding-subsidy-approved'
          className={`inline-flex items-center gap-2 text-sm ${canPublish ? 'cursor-pointer' : 'cursor-not-allowed opacity-60'}`}
        >
          <Checkbox
            id='maas-edit-binding-subsidy-approved'
            checked={subsidyApproved}
            disabled={!canPublish}
            onCheckedChange={(checked) => {
              if (!canPublish) return
              setSubsidyApproved(Boolean(checked))
              setSubsidyTouched(true)
            }}
          />
          <span>{t('Subsidy Approved (allow negative margin)')}</span>
        </label>
        <div className='flex flex-col gap-1.5'>
          <Label htmlFor='maas-edit-binding-exec-config'>
            {t('Execution Config (Optional JSON)')}
          </Label>
          <Textarea
            id='maas-edit-binding-exec-config'
            className='min-h-[90px] font-mono text-xs'
            value={executionConfigText}
            disabled={!canWriteCatalog}
            onChange={(event) => {
              setExecutionConfigText(event.target.value)
              if (executionConfigError) setExecutionConfigError(null)
            }}
            placeholder={t('Leave empty to keep existing config')}
          />
          <p className='text-muted-foreground text-xs'>
            {t('Reserved metadata (not enforced at runtime yet).')}
          </p>
          {executionConfigError && (
            <p className='text-destructive text-xs'>{executionConfigError}</p>
          )}
        </div>
        <div className='flex justify-end gap-2 pt-2'>
          <Button type='button' variant='outline' onClick={props.onClose}>
            {t('Cancel')}
          </Button>
          <Button
            type='submit'
            disabled={
              props.isPending ||
              isResolvingCostPrice ||
              (canWriteCatalog
                ? !upstreamModel.trim() ||
                  !protocol.trim() ||
                  scenarios.length === 0
                : !canWriteBilling && !canPublish)
            }
          >
            {t('Save Changes')}
          </Button>
        </div>
      </form>
    </Dialog>
  )
}
