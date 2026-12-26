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
import { useTranslation } from 'react-i18next'

import { GroupBadge } from '@/components/group-badge'
import { StatusBadge } from '@/components/status-badge'
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { cn } from '@/lib/utils'

import {
  getChannelGroupDisplayLabel,
  hasFriendlyChannelGroupLabel,
} from '../lib/channel-display'

const SENSITIVE_MASK = '••••'

export interface ChannelGroupBadgeProps {
  group: string
  sensitiveVisible?: boolean
  size?: 'sm' | 'md'
  className?: string
}

/**
 * Channel-scoped wrapper over shared {@link GroupBadge} that displays friendly
 * names for standard visibility groups (`default`, `authorized`, `internal`)
 * while preserving the raw group key in a tooltip and leaving other features'
 * GroupBadge behavior untouched.
 */
export function ChannelGroupBadge(props: ChannelGroupBadgeProps) {
  const { t } = useTranslation()
  const visible = props.sensitiveVisible ?? true

  if (!visible) {
    return (
      <StatusBadge
        label={SENSITIVE_MASK}
        variant='neutral'
        size={props.size ?? 'sm'}
        copyable={false}
        showDot={false}
        className={cn('min-w-0 shrink overflow-hidden', props.className)}
      />
    )
  }

  const rawGroup = props.group.trim()
  const friendlyLabel = getChannelGroupDisplayLabel(rawGroup, t)
  const showRawTooltip = hasFriendlyChannelGroupLabel(rawGroup)

  const badge = (
    <GroupBadge
      group={rawGroup}
      label={friendlyLabel}
      size={props.size ?? 'sm'}
      className={props.className}
    />
  )

  if (!showRawTooltip) {
    return badge
  }

  return (
    <Tooltip>
      <TooltipTrigger render={<span className='inline-flex min-w-0' />}>
        {badge}
      </TooltipTrigger>
      <TooltipContent side='top'>
        <span className='font-mono text-xs'>
          {t('Group key: {{group}}', { group: rawGroup })}
        </span>
      </TooltipContent>
    </Tooltip>
  )
}
