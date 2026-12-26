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
import { useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { getCurrencyDisplay, getCurrencyLabel } from '@/lib/currency'
import { formatQuota, parseQuotaFromDollars } from '@/lib/format'
import { handleServerError } from '@/lib/handle-server-error'
import { cn } from '@/lib/utils'

import { adjustUserQuota } from '../api'
import type { QuotaAdjustMode } from '../types'

interface UserQuotaDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  userId: number
  currentQuota: number
  onSuccess: () => void
}

const STRICT_DECIMAL_RE = /^-?\d+(\.\d+)?$/

export function UserQuotaDialog(props: UserQuotaDialogProps) {
  const { t } = useTranslation()
  const [trackedUserId, setTrackedUserId] = useState(props.userId)
  const [mode, setMode] = useState<QuotaAdjustMode>('add')
  const [amount, setAmount] = useState('')
  const [loading, setLoading] = useState(false)
  const submittingRef = useRef(false)

  if (trackedUserId !== props.userId) {
    setTrackedUserId(props.userId)
    setAmount('')
    setMode('add')
  }

  const { meta: currencyMeta } = getCurrencyDisplay()
  const currencyLabel = getCurrencyLabel()
  const tokensOnly = currencyMeta.kind === 'tokens'

  const trimmedAmount = amount.trim()
  const parsedAmount = STRICT_DECIMAL_RE.test(trimmedAmount)
    ? Number(trimmedAmount)
    : Number.NaN
  const computedQuota = Number.isFinite(parsedAmount)
    ? parseQuotaFromDollars(parsedAmount)
    : Number.NaN

  let validationError: string | null = null
  if (trimmedAmount !== '') {
    if (!Number.isFinite(parsedAmount) || !Number.isSafeInteger(computedQuota)) {
      validationError = t('Please enter a valid number')
    } else if (tokensOnly && !Number.isInteger(parsedAmount)) {
      validationError = t('Amount must be a whole number')
    } else if (mode !== 'override' && (parsedAmount <= 0 || computedQuota <= 0)) {
      validationError = t('Amount must be greater than 0')
    }
  }

  const canSubmit = trimmedAmount !== '' && validationError === null

  const getPreviewText = () => {
    const current = props.currentQuota
    if (!canSubmit) {
      return `${t('Current quota')}: ${formatQuota(current)}`
    }
    switch (mode) {
      case 'add':
        return `${t('Current quota')}: ${formatQuota(current)}  +${formatQuota(computedQuota)} = ${formatQuota(current + computedQuota)}`
      case 'subtract':
        return `${t('Current quota')}: ${formatQuota(current)}  -${formatQuota(computedQuota)} = ${formatQuota(current - computedQuota)}`
      case 'override':
        return `${t('Current quota')}: ${formatQuota(current)} → ${formatQuota(computedQuota)}`
      default:
        return ''
    }
  }

  const handleOpenChange = (nextOpen: boolean) => {
    if (loading && !nextOpen) return
    if (!nextOpen) {
      setAmount('')
      setMode('add')
    }
    props.onOpenChange(nextOpen)
  }

  const handleConfirm = async () => {
    if (submittingRef.current || loading || !canSubmit) return

    submittingRef.current = true
    setLoading(true)
    try {
      const result = await adjustUserQuota({
        id: props.userId,
        action: 'add_quota',
        mode,
        value: computedQuota,
      })
      if (result.success) {
        toast.success(t('Quota adjusted successfully'))
        setAmount('')
        setMode('add')
        props.onOpenChange(false)
        props.onSuccess()
      } else {
        handleServerError(result, t('Failed to adjust quota'))
      }
    } catch (e: unknown) {
      handleServerError(e, t('Failed to adjust quota'))
    } finally {
      submittingRef.current = false
      setLoading(false)
    }
  }

  const handleCancel = () => {
    handleOpenChange(false)
  }

  const placeholder = tokensOnly
    ? t('Enter amount in tokens')
    : t('Enter amount in {{currency}}', { currency: currencyLabel })

  return (
    <Dialog
      open={props.open}
      onOpenChange={handleOpenChange}
      title={t('Adjust Quota')}
      description={t('Select an operation mode and enter the amount')}
      contentHeight='auto'
      bodyClassName='space-y-4'
      footer={
        <>
          <Button variant='outline' onClick={handleCancel} disabled={loading}>
            {t('Cancel')}
          </Button>
          <Button onClick={handleConfirm} disabled={loading || !canSubmit}>
            {loading ? t('Processing...') : t('Confirm')}
          </Button>
        </>
      }
    >
      <div className='space-y-4'>
        <div className='text-muted-foreground text-sm'>{getPreviewText()}</div>

        <div className='space-y-2'>
          <Label>{t('Mode')}</Label>
          <div className='flex gap-1'>
            {(['add', 'subtract', 'override'] as const).map((m) => (
              <Button
                key={m}
                type='button'
                variant='outline'
                size='sm'
                disabled={loading}
                className={cn(
                  mode === m &&
                    'bg-primary text-primary-foreground hover:bg-primary/90 hover:text-primary-foreground'
                )}
                onClick={() => {
                  setMode(m)
                  setAmount('')
                }}
              >
                {m === 'add' && t('Add')}
                {!(m === 'add') && m === 'subtract' && t('Subtract')}
                {!(m === 'add') && !(m === 'subtract') && t('Override')}
              </Button>
            ))}
          </div>
        </div>

        <div className='space-y-2'>
          <Label htmlFor='user-quota-adjust-amount'>
            {t('Amount')} ({currencyLabel})
          </Label>
          <Input
            id='user-quota-adjust-amount'
            type='text'
            inputMode={tokensOnly ? 'numeric' : 'decimal'}
            placeholder={placeholder}
            value={amount}
            disabled={loading}
            aria-invalid={validationError !== null}
            onChange={(e) => setAmount(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') void handleConfirm()
            }}
          />
          {validationError && (
            <p className='text-destructive text-xs'>{validationError}</p>
          )}
        </div>
      </div>
    </Dialog>
  )
}
