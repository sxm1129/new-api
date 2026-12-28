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
import { flexRender, type Row } from '@tanstack/react-table'
import { memo } from 'react'
import { useTranslation } from 'react-i18next'

import { StatusBadge, StatusBadgeTypeContext } from '@/components/status-badge'

import { CHANNEL_STATUS } from '../constants'
import {
  getChannelCostMultiplier,
  isTagAggregateRow,
  parseChannelSettings,
  parseGroupsList,
  parseModelsList,
} from '../lib'
import type { Channel } from '../types'
import { ChannelCostBadge } from './channel-cost-badge'
import { ChannelGroupBadge } from './channel-group-badge'
import { ChannelModelsPreview } from './channel-models-preview'
import { ChannelRowActionsLayoutContext } from './channel-row-actions-context'
import { ChannelProtocolTag } from './channel-type-badge'
import { useChannels } from './channels-provider'

const SENSITIVE_MASK = '••••'

/**
 * Upgraded channel card prioritizing business supplier, channel name, cost
 * discount, supported model preview, and friendly visibility groups while
 * keeping technical wire protocol as a compact secondary badge.
 */
function ChannelCardComponent(props: {
  row: Row<Channel>
  isSelected: boolean
  reorderEnabled?: boolean
  readOnly?: boolean
  onModelClick?: (modelName: string) => void
}) {
  const { t } = useTranslation()
  const { sensitiveVisible } = useChannels()
  const channel = props.row.original
  const isTagRow = isTagAggregateRow(channel)
  const cells = props.row.getAllCells()

  const renderCell = (id: string) => {
    const cell = cells.find((c) => c.column.id === id)
    if (!cell || !cell.column.columnDef.cell) {
      return null
    }
    return flexRender(cell.column.columnDef.cell, cell.getContext())
  }

  const groups = parseGroupsList(channel.group ?? '')
  const models = parseModelsList(channel.models ?? '')
  const supplierTag = (channel.tag ?? '').trim()
  let supplierBadgeLabel = t('Untagged')
  if (supplierTag) {
    supplierBadgeLabel = sensitiveVisible ? supplierTag : SENSITIVE_MASK
  }
  const showSupplierColor = Boolean(supplierTag) && sensitiveVisible
  const settings = parseChannelSettings(channel.setting)
  const costMultiplier = getChannelCostMultiplier(channel)

  const reorderCell = props.reorderEnabled ? renderCell('reorder') : null
  const selectCell = renderCell('select')
  const nameCell = renderCell('name')
  const statusCell = renderCell('status')
  const actionsCell = props.readOnly ? null : renderCell('actions')
  const priorityCell = renderCell('priority')
  const weightCell = renderCell('weight')
  const balanceCell = renderCell('balance')
  const responseCell = renderCell('response_time')
  const testCell = renderCell('test_time')

  const labelClass = 'text-muted-foreground text-[11px] font-medium select-none'

  const showStatusBadge =
    isTagRow ||
    (channel.status !== CHANNEL_STATUS.ENABLED &&
      channel.status !== CHANNEL_STATUS.MANUAL_DISABLED)

  return (
    <ChannelRowActionsLayoutContext.Provider value='card'>
      <div
        data-state={props.isSelected ? 'selected' : undefined}
        className='flex min-w-0 flex-col gap-3'
      >
        {/* Row 1: selection + supplier tag + cost multiplier, with status + actions */}
        <div className='flex items-center justify-between gap-2'>
          <div className='flex min-w-0 flex-1 flex-wrap items-center gap-1.5'>
            {reorderCell}
            {!isTagRow && selectCell && (
              <span className='shrink-0'>{selectCell}</span>
            )}
            {!isTagRow && (
              <StatusBadge
                label={supplierBadgeLabel}
                autoColor={showSupplierColor ? supplierTag : undefined}
                variant={showSupplierColor ? undefined : 'neutral'}
                size='sm'
                copyable={false}
                showDot={false}
                className='max-w-[160px]'
              />
            )}
            {!isTagRow && <ChannelCostBadge multiplier={costMultiplier} />}
          </div>
          <div className='flex shrink-0 items-center gap-1.5'>
            {showStatusBadge && statusCell}
            {actionsCell}
          </div>
        </div>

        {/* Row 2: identity (#ID + channel name + compact protocol) & Priority/Weight/Metrics */}
        <StatusBadgeTypeContext.Provider value='text'>
          <div className='grid grid-cols-[minmax(0,1fr)_auto_auto] items-start gap-3'>
            <div className='min-w-0 space-y-1 overflow-hidden text-sm'>
              {!isTagRow && (
                <div className='flex flex-wrap items-center gap-1.5'>
                  <span className={labelClass}>
                    #{sensitiveVisible ? channel.id : SENSITIVE_MASK}
                  </span>
                  <ChannelProtocolTag
                    type={channel.type}
                    pluginKey={settings.task_plugin_key}
                  />
                </div>
              )}
              {nameCell}
            </div>
            <div
              data-column-id='priority'
              className='flex min-w-0 flex-col gap-1'
            >
              <span className={labelClass}>{t('Priority')}</span>
              {priorityCell}
            </div>
            <div className='flex min-w-0 flex-col gap-1'>
              <span className={labelClass}>{t('Weight')}</span>
              {weightCell}
            </div>
            <dl className='col-span-3 grid grid-cols-subgrid gap-y-1'>
              <div className='row-span-2 grid min-w-0 grid-rows-subgrid'>
                <dt className={labelClass}>{t('Used / Remaining')}</dt>
                <dd className='min-w-0 text-sm tabular-nums [&_[data-slot=status-badge]]:!ml-0 [&>div]:ml-0 [&>div]:flex-wrap [&>div]:gap-x-3'>
                  {balanceCell ?? (
                    <span className='text-muted-foreground'>-</span>
                  )}
                </dd>
              </div>
              <div className='row-span-2 grid min-w-0 grid-rows-subgrid'>
                <dt className={labelClass}>{t('Response')}</dt>
                <dd className='min-w-0 text-sm tabular-nums [&_[data-slot=status-badge]]:!ml-0'>
                  {responseCell ?? (
                    <span className='text-muted-foreground'>-</span>
                  )}
                </dd>
              </div>
              <div className='row-span-2 grid min-w-0 grid-rows-subgrid'>
                <dt className={labelClass}>{t('Last Tested')}</dt>
                <dd className='min-w-0 text-sm [&_[data-slot=status-badge]]:!ml-0'>
                  {testCell ?? <span className='text-muted-foreground'>-</span>}
                </dd>
              </div>
            </dl>
          </div>
        </StatusBadgeTypeContext.Provider>

        {/* Row 3: supported models preview */}
        {!isTagRow && models.length > 0 && (
          <div className='border-border/60 border-t pt-2'>
            <ChannelModelsPreview
              models={models}
              modelMapping={channel.model_mapping}
              maxVisible={3}
              onModelClick={props.onModelClick}
            />
          </div>
        )}

        {/* Row 4: friendly visibility groups footer */}
        <div className='min-w-0'>
          {groups.length > 0 ? (
            <div className='-ml-1.5 flex min-w-0 flex-wrap gap-1'>
              {groups.map((g) => (
                <ChannelGroupBadge
                  key={g}
                  group={g}
                  sensitiveVisible={sensitiveVisible}
                  size='sm'
                />
              ))}
            </div>
          ) : (
            <span className='text-muted-foreground text-sm'>-</span>
          )}
        </div>
      </div>
    </ChannelRowActionsLayoutContext.Provider>
  )
}

export const ChannelCard = memo(ChannelCardComponent)
