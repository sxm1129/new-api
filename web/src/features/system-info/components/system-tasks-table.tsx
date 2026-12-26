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
import { Eye } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { StaticDataTable } from '@/components/data-table'
import { Dialog } from '@/components/dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Progress } from '@/components/ui/progress'
import {
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import type {
  SystemTask,
  SystemTaskStatus,
} from '@/features/system-settings/types'
import { toIntlLocale } from '@/i18n/languages'
import { formatTimestampRelative, formatTimestampToDate } from '@/lib/format'
import { cn } from '@/lib/utils'

import { SYSTEM_TASK_TYPE_LABEL } from '../constants'

const STATUS_VARIANT: Record<SystemTaskStatus, 'secondary' | 'destructive'> = {
  pending: 'secondary',
  running: 'secondary',
  succeeded: 'secondary',
  failed: 'destructive',
}

const STATUS_CLASS_NAME: Record<SystemTaskStatus, string> = {
  pending:
    'bg-amber-50 text-amber-700 dark:bg-amber-500/15 dark:text-amber-300',
  running:
    'bg-sky-50 text-sky-700 dark:bg-sky-500/15 dark:text-sky-300 [&_span]:bg-sky-500',
  succeeded:
    'bg-emerald-50 text-emerald-700 dark:bg-emerald-500/15 dark:text-emerald-300',
  failed: '',
}

const STATUS_DOT_CLASS_NAME: Record<SystemTaskStatus, string> = {
  pending: 'bg-amber-500',
  running: 'bg-sky-500',
  succeeded: 'bg-emerald-500',
  failed: 'bg-destructive',
}

const PROGRESS_BAR_CLASS_NAME: Record<SystemTaskStatus, string> = {
  pending: '[&_[data-slot=progress-indicator]]:bg-amber-500',
  running: '[&_[data-slot=progress-indicator]]:bg-sky-500',
  succeeded: '[&_[data-slot=progress-indicator]]:bg-emerald-500',
  failed: '[&_[data-slot=progress-indicator]]:bg-destructive',
}

const TYPE_DISPLAY_ID: Record<string, string> = {
  midjourney_poll: 'drawing_task_poll',
}

type ResultBadge = {
  key: string
  label: string
  tone?: 'default' | 'success' | 'danger' | 'warning'
}

const RESULT_METRIC_KEYS: ReadonlyArray<{
  field: string
  labelKey: string
  tone?: ResultBadge['tone']
}> = [
  { field: 'tested', labelKey: 'Tested' },
  { field: 'succeeded', labelKey: 'Succeeded', tone: 'success' },
  { field: 'failed', labelKey: 'Failed', tone: 'danger' },
  { field: 'skipped', labelKey: 'Skipped', tone: 'warning' },
  { field: 'enabled', labelKey: 'Enabled', tone: 'success' },
  { field: 'disabled', labelKey: 'Disabled', tone: 'warning' },
  { field: 'queried', labelKey: 'Queried' },
  { field: 'deleted_count', labelKey: 'Deleted' },
  { field: 'processed', labelKey: 'Processed' },
  { field: 'updated', labelKey: 'Updated' },
]

function extractResultBadges(
  task: SystemTask,
  t: (key: string) => string
): ResultBadge[] {
  if (!task.result || typeof task.result !== 'object') return []
  const record = task.result as Record<string, unknown>
  const badges: ResultBadge[] = []
  for (const metric of RESULT_METRIC_KEYS) {
    const val = record[metric.field]
    if (typeof val === 'number' && Number.isFinite(val)) {
      if (val === 0 && metric.field !== 'tested' && metric.field !== 'queried') {
        continue
      }
      badges.push({
        key: metric.field,
        label: `${t(metric.labelKey)}: ${val}`,
        tone: metric.tone,
      })
    }
  }
  return badges
}

function getResultBadgeClass(tone?: ResultBadge['tone']): string {
  switch (tone) {
    case 'success':
      return 'bg-emerald-50 text-emerald-700 dark:bg-emerald-500/15 dark:text-emerald-300'
    case 'danger':
      return 'bg-destructive/10 text-destructive'
    case 'warning':
      return 'bg-amber-50 text-amber-700 dark:bg-amber-500/15 dark:text-amber-300'
    default:
      return ''
  }
}

function getProgress(task: SystemTask): number | null {
  const progress = (task.state as { progress?: unknown } | undefined)?.progress
  if (typeof progress !== 'number' || Number.isNaN(progress)) return null
  return Math.min(100, Math.max(0, progress))
}

type SystemTasksTableProps = {
  tasks: SystemTask[]
}

export function SystemTasksTable(props: SystemTasksTableProps) {
  const { t, i18n } = useTranslation()
  const [selectedTaskId, setSelectedTaskId] = useState<string | null>(null)
  const selectedTask = selectedTaskId
    ? (props.tasks.find((task) => task.task_id === selectedTaskId) ?? null)
    : null

  return (
    <>
      <StaticDataTable tableClassName='min-w-[960px]'>
        <TableHeader>
          <TableRow className='bg-muted/40 hover:bg-muted/40'>
            <TableHead className='h-9 w-[240px] px-4 text-xs'>
              {t('Type')}
            </TableHead>
            <TableHead className='h-9 w-[120px] text-xs'>
              {t('Status')}
            </TableHead>
            <TableHead className='h-9 w-[170px] text-xs'>
              {t('Progress')}
            </TableHead>
            <TableHead className='h-9 min-w-[200px] text-xs'>
              {t('Executor')}
            </TableHead>
            <TableHead className='h-9 w-[150px] text-xs'>
              {t('Updated')}
            </TableHead>
            <TableHead className='h-9 min-w-[240px] pr-4 text-xs'>
              {t('Detail')}
            </TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {props.tasks.map((task) => {
            const progress = getProgress(task)
            const resultBadges = extractResultBadges(task, t)
            const hasDetails = Boolean(task.error || task.result || task.state)
            return (
              <TableRow key={task.task_id} className='hover:bg-muted/30'>
                <TableCell className='px-4 py-3 align-middle'>
                  <div className='space-y-0.5'>
                    <div className='font-medium'>
                      {t(SYSTEM_TASK_TYPE_LABEL[task.type] ?? task.type)}
                    </div>
                    <div className='text-muted-foreground font-mono text-[11px]'>
                      {TYPE_DISPLAY_ID[task.type] ?? task.type}
                    </div>
                  </div>
                </TableCell>
                <TableCell className='py-3 align-middle'>
                  <Badge
                    variant={STATUS_VARIANT[task.status]}
                    className={cn('gap-1.5', STATUS_CLASS_NAME[task.status])}
                  >
                    <span
                      className={cn(
                        'size-1.5 rounded-full',
                        STATUS_DOT_CLASS_NAME[task.status]
                      )}
                      aria-hidden='true'
                    />
                    {t(task.status)}
                  </Badge>
                </TableCell>
                <TableCell className='py-3 align-middle'>
                  <div className='flex items-center gap-2'>
                    <Progress
                      value={progress ?? 0}
                      className={cn(
                        'w-24',
                        PROGRESS_BAR_CLASS_NAME[task.status]
                      )}
                    />
                    <span className='text-muted-foreground w-10 text-right text-xs tabular-nums'>
                      {progress === null ? '-' : `${progress}%`}
                    </span>
                  </div>
                </TableCell>
                <TableCell className='text-muted-foreground max-w-[240px] truncate py-3 align-middle font-mono text-xs'>
                  {task.locked_by || '-'}
                </TableCell>
                <TableCell
                  className='text-muted-foreground py-3 align-middle text-xs whitespace-nowrap'
                  title={formatTimestampToDate(task.updated_at)}
                >
                  {formatTimestampRelative(
                    task.updated_at,
                    'seconds',
                    toIntlLocale(i18n.language)
                  )}
                </TableCell>
                <TableCell className='py-3 pr-4 align-middle text-xs'>
                  <div className='flex items-center justify-between gap-2'>
                    <div className='min-w-0 flex-1 space-y-1'>
                      {task.error && (
                        <div
                          className='text-destructive max-w-[240px] truncate'
                          title={task.error}
                        >
                          {task.error}
                        </div>
                      )}
                      {resultBadges.length > 0 && (
                        <div className='flex flex-wrap gap-1'>
                          {resultBadges.map((badge) => (
                            <Badge
                              key={badge.key}
                              variant='secondary'
                              className={cn(
                                'px-1.5 py-0 text-[11px] font-normal tabular-nums',
                                getResultBadgeClass(badge.tone)
                              )}
                            >
                              {badge.label}
                            </Badge>
                          ))}
                        </div>
                      )}
                      {!task.error && resultBadges.length === 0 && (
                        <span className='text-muted-foreground'>-</span>
                      )}
                    </div>
                    {hasDetails && (
                      <Button
                        type='button'
                        variant='ghost'
                        size='icon'
                        className='size-7 shrink-0'
                        aria-label={t('View Details')}
                        onClick={() => setSelectedTaskId(task.task_id)}
                      >
                        <Eye className='size-3.5' aria-hidden='true' />
                      </Button>
                    )}
                  </div>
                </TableCell>
              </TableRow>
            )
          })}
        </TableBody>
      </StaticDataTable>

      <Dialog
        open={selectedTask !== null}
        onOpenChange={(open) => {
          if (!open) setSelectedTaskId(null)
        }}
        title={
          selectedTask
            ? t(SYSTEM_TASK_TYPE_LABEL[selectedTask.type] ?? selectedTask.type)
            : t('Detail')
        }
        description={selectedTask?.task_id}
        contentHeight='auto'
        bodyClassName='space-y-3'
      >
        {selectedTask && (
          <div className='space-y-3 text-xs'>
            <div className='grid grid-cols-2 gap-2 rounded-lg border p-3'>
              <div>
                <div className='text-muted-foreground'>{t('Status')}</div>
                <div className='mt-0.5 font-medium'>{t(selectedTask.status)}</div>
              </div>
              <div>
                <div className='text-muted-foreground'>{t('Updated')}</div>
                <div className='mt-0.5 font-mono'>
                  {formatTimestampToDate(selectedTask.updated_at)}
                </div>
              </div>
              {selectedTask.locked_by && (
                <div className='col-span-2'>
                  <div className='text-muted-foreground'>{t('Executor')}</div>
                  <div className='mt-0.5 font-mono break-all'>
                    {selectedTask.locked_by}
                  </div>
                </div>
              )}
            </div>

            {selectedTask.error && (
              <div className='border-destructive/30 bg-destructive/5 text-destructive rounded-lg border p-3 break-words'>
                {selectedTask.error}
              </div>
            )}

            {selectedTask.result && (
              <div className='space-y-1'>
                <div className='text-muted-foreground font-medium'>
                  {t('Result')}
                </div>
                <pre className='bg-muted/50 max-h-60 overflow-auto rounded-lg border p-3 font-mono text-[11px]'>
                  {JSON.stringify(selectedTask.result, null, 2)}
                </pre>
              </div>
            )}

            {selectedTask.state && (
              <div className='space-y-1'>
                <div className='text-muted-foreground font-medium'>
                  {t('State')}
                </div>
                <pre className='bg-muted/50 max-h-48 overflow-auto rounded-lg border p-3 font-mono text-[11px]'>
                  {JSON.stringify(selectedTask.state, null, 2)}
                </pre>
              </div>
            )}
          </div>
        )}
      </Dialog>
    </>
  )
}
