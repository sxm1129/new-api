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
import { Minus, Plus } from 'lucide-react'
import { useState, useRef } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { cn } from '@/lib/utils'

import { ROUTING_LIMITS, isManualRoutingValue } from '../constants'

interface NumericSpinnerInputProps {
  value: number | null | undefined
  onChange: (value: number) => void
  onCommit?: () => void
  field: keyof typeof ROUTING_LIMITS
  step?: number
  disabled?: boolean
  className?: string
  fieldLabel: string
}

export function NumericSpinnerInput({
  value,
  onChange,
  onCommit,
  field,
  step = 1,
  disabled = false,
  className,
  fieldLabel,
}: NumericSpinnerInputProps) {
  const { t } = useTranslation()
  // null closes the editor. Until the user types, show the latest value
  // supplied by the row, including a refresh or a failed save rollback.
  const [draft, setDraft] = useState<{ text?: string } | null>(null)
  const editing = draft !== null
  const localValue = draft?.text ?? String(value ?? 0)
  // A missing value (including a mixed tag) is distinct from an explicit zero.
  const displayValue = value == null ? '–' : String(value)
  const inputRef = useRef<HTMLInputElement>(null)

  const limits = ROUTING_LIMITS[field]
  const number = Number(localValue)
  const valid =
    /^-?\d+$/.test(localValue) && isManualRoutingValue(field, number)
  const hint = [t(limits.message)]
  if (
    field === 'priority' &&
    value != null &&
    !isManualRoutingValue(field, value)
  ) {
    hint.push(
      t('Legacy or sort-generated priority. Leave unchanged to preserve it.')
    )
  }
  if (
    field === 'weight' &&
    number === 0 &&
    (value != null || draft?.text !== undefined)
  ) {
    hint.push(t('Channels with zero weight can still receive requests.'))
  }
  const adjust = (event: React.MouseEvent, delta: number) => {
    event.stopPropagation()
    const next = number + delta
    if (!disabled && valid && isManualRoutingValue(field, next)) onChange(next)
  }

  const handleStartEdit = () => {
    if (disabled) return
    setDraft({})
    requestAnimationFrame(() => inputRef.current?.select())
  }

  const handleInputChange = (e: React.ChangeEvent<HTMLInputElement>) => {
    const raw = e.target.value
    setDraft({ text: raw })
  }

  const commitValue = () => {
    setDraft(null)
    if (disabled || draft?.text === undefined) return
    if (number === value && valid) return
    if (!valid) {
      toast.error(t(limits.message))
      return
    }
    onChange(number)
  }

  const handleControlBlur = (e: React.FocusEvent<HTMLDivElement>) => {
    if (
      e.relatedTarget instanceof Node &&
      e.currentTarget.contains(e.relatedTarget)
    ) {
      return
    }
    onCommit?.()
  }

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Enter') {
      e.preventDefault()
      // Blurring routes Enter through the same focusout path as clicking
      // away (input onBlur -> commitValue, container onBlur -> onCommit),
      // so commit and onCommit each fire exactly once.
      inputRef.current?.blur()
    } else if (e.key === 'Escape') {
      setDraft(null)
    }
  }

  const atMin = !valid || number - step < limits.min
  const atMax = !valid || number + step > limits.max

  return (
    <div className={cn('inline-flex items-center', className)}>
      <div
        onBlur={handleControlBlur}
        className={cn(
          'group/spinner border-input inline-flex h-7 items-center gap-0 rounded-md border transition-colors',
          !disabled && 'hover:bg-muted/60',
          editing && 'bg-muted/60 ring-primary/30 ring-1'
        )}
      >
        <button
          type='button'
          aria-label={t('Decrement {{field}}', { field: fieldLabel })}
          onClick={(e) => adjust(e, -step)}
          disabled={disabled || atMin}
          className={cn(
            'text-muted-foreground/0 group-hover/spinner:text-muted-foreground focus-visible:text-foreground flex h-7 w-6 shrink-0 items-center justify-center rounded-l-md transition-colors',
            !disabled &&
              !atMin &&
              'group-hover/spinner:hover:text-foreground group-hover/spinner:hover:bg-muted',
            (disabled || atMin) && 'group-hover/spinner:opacity-30'
          )}
        >
          <Minus className='size-3' />
        </button>

        {editing ? (
          <input
            data-slot='numeric-spinner-value'
            ref={inputRef}
            aria-label={fieldLabel}
            aria-invalid={!valid}
            aria-description={hint.join(' ')}
            type='text'
            value={localValue}
            onChange={handleInputChange}
            onBlur={commitValue}
            onKeyDown={handleKeyDown}
            className='h-7 w-16 bg-transparent text-center font-mono text-sm outline-none'
            autoFocus
          />
        ) : (
          <button
            data-slot='numeric-spinner-value'
            type='button'
            onClick={handleStartEdit}
            disabled={disabled}
            aria-label={`${fieldLabel} ${displayValue}`}
            title={[displayValue, ...hint].join(' · ')}
            aria-description={hint.join(' ')}
            className={cn(
              'h-7 min-w-8 max-w-16 cursor-text truncate px-1 text-center font-mono text-sm tabular-nums',
              disabled && 'cursor-default opacity-50'
            )}
          >
            {displayValue}
          </button>
        )}

        <button
          type='button'
          aria-label={t('Increment {{field}}', { field: fieldLabel })}
          onClick={(e) => adjust(e, step)}
          disabled={disabled || atMax}
          className={cn(
            'text-muted-foreground/0 group-hover/spinner:text-muted-foreground focus-visible:text-foreground flex h-7 w-6 shrink-0 items-center justify-center rounded-r-md transition-colors',
            !disabled &&
              !atMax &&
              'group-hover/spinner:hover:text-foreground group-hover/spinner:hover:bg-muted',
            (disabled || atMax) && 'group-hover/spinner:opacity-30'
          )}
        >
          <Plus className='size-3' />
        </button>
      </div>
    </div>
  )
}
