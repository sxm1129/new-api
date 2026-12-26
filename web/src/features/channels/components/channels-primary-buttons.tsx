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
import { getRouteApi } from '@tanstack/react-router'
import {
  Plus,
  MoreHorizontal,
  Settings2,
  Trash2,
  TestTube,
  DollarSign,
  ListChecks,
  RefreshCw,
  ArrowUpFromLine,
  Building2,
  GitBranch,
} from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuCheckboxItem,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuShortcut,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { ToggleGroup, ToggleGroupItem } from '@/components/ui/toggle-group'
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { NodeSyncIndicator } from '@/features/system-info/components/node-sync-indicator'
import {
  ADMIN_PERMISSION_ACTIONS,
  ADMIN_PERMISSION_RESOURCES,
  hasPermission,
} from '@/lib/admin-permissions'
import { useAuthStore } from '@/stores/auth-store'

import {
  handleDeleteAllDisabled,
  handleFixAbilities,
  handleTestAllChannels,
  handleUpdateAllBalances,
} from '../lib'
import type { ChannelSortBy } from '../types'
import { ChannelSortControl } from './channel-priority-controls'
import {
  readStoredChannelStatusFilter,
  syncChannelStatusFilterStorage,
} from './channels-columns'
import { useChannels } from './channels-provider'

const route = getRouteApi('/_authenticated/channels/')

export function ChannelsPrimaryButtons() {
  const { t } = useTranslation()
  const search = route.useSearch()
  const navigate = route.useNavigate()
  const activeView = search.view ?? 'provider'
  const providerFilters = useRef<
    Pick<typeof search, 'model' | 'group' | 'type' | 'status'> | undefined
  >(undefined)
  useEffect(() => {
    if (activeView !== 'provider') return
    const stored = readStoredChannelStatusFilter()
    providerFilters.current = {
      model: search.model,
      group: search.group,
      type: search.type,
      status: search.status ?? (stored ? [stored] : undefined),
    }
  }, [activeView, search.model, search.group, search.type, search.status])
  const {
    setOpen,
    setCurrentRow,
    sorting,
    setSorting,
    batchMode,
    setBatchMode,
    setPriorityActionContainer,
    upstream,
  } = useChannels()
  const queryClient = useQueryClient()
  const [showDeleteDialog, setShowDeleteDialog] = useState(false)
  const [showConsistencyDialog, setShowConsistencyDialog] = useState(false)
  const [showApplyAllDialog, setShowApplyAllDialog] = useState(false)
  const [isRepairingConsistency, setIsRepairingConsistency] = useState(false)
  const currentUser = useAuthStore((s) => s.auth.user)
  const canOperate = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.CHANNEL,
    ADMIN_PERMISSION_ACTIONS.OPERATE
  )
  const canWrite = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.CHANNEL,
    ADMIN_PERMISSION_ACTIONS.WRITE
  )
  const canEditSensitive = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.CHANNEL,
    ADMIN_PERMISSION_ACTIONS.SENSITIVE_WRITE
  )
  const canBatchMutate = canOperate || canWrite || canEditSensitive

  const handleBatchModeToggle = (checked: boolean) => {
    setBatchMode(checked)
  }

  const handleViewChange = (values: string[]) => {
    const nextView = values[0]
    if (
      nextView === activeView ||
      (nextView !== 'provider' && nextView !== 'model-routing')
    ) {
      return
    }
    const restore =
      nextView === 'provider' ? providerFilters.current : undefined
    if (restore) syncChannelStatusFilterStorage(restore.status?.[0])
    void navigate({
      search: (previous) => ({
        ...previous,
        view: nextView,
        singlePointOnly: undefined,
        disabledOnly: undefined,
        model: undefined,
        ...restore,
        page: undefined,
      }),
    })
  }

  return (
    <>
      <div className='flex flex-wrap items-center gap-2'>
        <NodeSyncIndicator topics={['channels']} />

        {/* Dual-perspective switcher: By Supplier vs By Model Routing */}
        <ToggleGroup
          value={[activeView]}
          onValueChange={handleViewChange}
          variant='outline'
          size='sm'
          aria-label={t('Channel View')}
        >
          <ToggleGroupItem
            value='provider'
            className='h-8 gap-1.5 px-2.5 text-xs'
          >
            <Building2 className='size-3.5' aria-hidden='true' />
            <span>{t('By Supplier')}</span>
          </ToggleGroupItem>
          <ToggleGroupItem
            value='model-routing'
            className='h-8 gap-1.5 px-2.5 text-xs'
          >
            <GitBranch className='size-3.5' aria-hidden='true' />
            <span>{t('By Model Routing')}</span>
          </ToggleGroupItem>
        </ToggleGroup>

        {activeView === 'provider' && (
          <div ref={setPriorityActionContainer} className='empty:hidden' />
        )}

        {/* Desktop: Batch toggle & sort controls (provider view only) */}
        {activeView === 'provider' && (
          <>
            <div className='bg-muted/40 hidden h-8 shrink-0 items-center gap-2.5 rounded-lg border px-2.5 sm:flex'>
              <div className='text-muted-foreground has-data-checked:text-foreground flex items-center gap-2'>
                <Label
                  htmlFor='channel-batch-mode'
                  className='cursor-pointer gap-1.5 text-xs whitespace-nowrap'
                >
                  <ListChecks className='size-3.5' aria-hidden />
                  {t('Batch Operations')}
                </Label>
                <Switch
                  id='channel-batch-mode'
                  size='sm'
                  checked={batchMode}
                  disabled={!canBatchMutate}
                  onCheckedChange={handleBatchModeToggle}
                />
              </div>
            </div>

            <ChannelSortControl
              field={(sorting[0]?.id ?? 'priority') as ChannelSortBy}
              desc={sorting[0]?.desc ?? true}
              onChange={(field, desc) => {
                setSorting([{ id: field, desc }])
                void navigate({
                  search: (previous) => ({ ...previous, page: 1 }),
                  replace: true,
                })
              }}
            />
          </>
        )}

        {/* Create Channel */}
        <Tooltip>
          <TooltipTrigger render={<span className='inline-flex' />}>
            <Button
              onClick={() => {
                if (!canEditSensitive) return
                setCurrentRow(null)
                setOpen('create-channel')
              }}
              disabled={!canEditSensitive}
            >
              <Plus className='h-4 w-4' />
              <span className='max-sm:hidden'>{t('Create Channel')}</span>
              <span className='sm:hidden'>{t('Create')}</span>
            </Button>
          </TooltipTrigger>
          {!canEditSensitive && (
            <TooltipContent>
              {t('No permission to perform this action')}
            </TooltipContent>
          )}
        </Tooltip>

        {/* More Actions */}
        <DropdownMenu>
          <DropdownMenuTrigger
            render={<Button variant='outline' size='icon' />}
            aria-label={t('More actions')}
          >
            <MoreHorizontal className='size-4' aria-hidden />
          </DropdownMenuTrigger>
          <DropdownMenuContent align='end' className='w-56'>
            {activeView === 'provider' && (
              <>
                <DropdownMenuCheckboxItem
                  className='sm:hidden'
                  checked={batchMode}
                  disabled={!canBatchMutate}
                  onCheckedChange={handleBatchModeToggle}
                >
                  <ListChecks className='mr-2 h-4 w-4' />
                  {t('Batch Operations')}
                </DropdownMenuCheckboxItem>
                <DropdownMenuSeparator className='sm:hidden' />
              </>
            )}

            <DropdownMenuItem
              onClick={() => {
                if (!canOperate) return
                handleTestAllChannels(queryClient)
              }}
              disabled={!canOperate}
            >
              {t('Test All Channels')}
              <DropdownMenuShortcut>
                <TestTube className='h-4 w-4' />
              </DropdownMenuShortcut>
            </DropdownMenuItem>

            <DropdownMenuItem
              onClick={() => {
                if (!canOperate) return
                handleUpdateAllBalances(queryClient)
              }}
              disabled={!canOperate}
            >
              {t('Update All Balances')}
              <DropdownMenuShortcut>
                <DollarSign className='h-4 w-4' />
              </DropdownMenuShortcut>
            </DropdownMenuItem>

            <DropdownMenuSeparator />

            <DropdownMenuItem
              onClick={() => {
                if (!canOperate) return
                void upstream.detectAllUpdates()
              }}
              disabled={!canOperate || upstream.detectAllLoading}
            >
              {t('Detect All Upstream Updates')}
              <DropdownMenuShortcut>
                <RefreshCw className='h-4 w-4' />
              </DropdownMenuShortcut>
            </DropdownMenuItem>

            <DropdownMenuItem
              onSelect={(e) => {
                e.preventDefault()
                if (!canWrite) return
                setShowApplyAllDialog(true)
              }}
              disabled={!canWrite || upstream.applyAllLoading}
            >
              {t('Apply All Upstream Updates')}
              <DropdownMenuShortcut>
                <ArrowUpFromLine className='h-4 w-4' />
              </DropdownMenuShortcut>
            </DropdownMenuItem>

            <DropdownMenuSeparator />

            <DropdownMenuItem
              onSelect={(e) => {
                e.preventDefault()
                if (!canOperate) return
                setShowConsistencyDialog(true)
              }}
              disabled={!canOperate}
            >
              {t('Repair Channel Consistency')}
              <DropdownMenuShortcut>
                <Settings2 className='h-4 w-4' />
              </DropdownMenuShortcut>
            </DropdownMenuItem>

            <DropdownMenuSeparator />

            <DropdownMenuItem
              onSelect={(e) => {
                e.preventDefault()
                if (!canEditSensitive) return
                setShowDeleteDialog(true)
              }}
              disabled={!canEditSensitive}
              className='text-destructive focus:text-destructive'
            >
              {t('Delete All Disabled')}
              <DropdownMenuShortcut>
                <Trash2 className='h-4 w-4' />
              </DropdownMenuShortcut>
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      <ConfirmDialog
        open={showDeleteDialog}
        onOpenChange={setShowDeleteDialog}
        title={t('Delete All Disabled Channels?')}
        desc={t(
          'This will permanently delete all manually and automatically disabled channels. This action cannot be undone.'
        )}
        destructive
        handleConfirm={() => {
          if (!canEditSensitive) return
          handleDeleteAllDisabled(queryClient, () => {})
          setShowDeleteDialog(false)
        }}
      />

      <ConfirmDialog
        open={showApplyAllDialog}
        onOpenChange={setShowApplyAllDialog}
        title={t('Apply All Upstream Updates')}
        desc={t(
          'This will apply detected upstream model additions and removals across all channels. Continue?'
        )}
        confirmText={t('Apply')}
        isLoading={upstream.applyAllLoading}
        handleConfirm={async () => {
          if (!canWrite) return
          await upstream.applyAllUpdates()
          setShowApplyAllDialog(false)
        }}
      />

      <ConfirmDialog
        open={showConsistencyDialog}
        onOpenChange={setShowConsistencyDialog}
        title={t('Repair channel consistency?')}
        desc={t(
          'This will rebuild the channel routing index from every channel configuration, including supported models, groups, priorities, and weights. Routing may be briefly incomplete while the rebuild is running. Continue?'
        )}
        confirmText={t('Repair')}
        isLoading={isRepairingConsistency}
        handleConfirm={async () => {
          setIsRepairingConsistency(true)
          try {
            await handleFixAbilities(queryClient, () => {})
            setShowConsistencyDialog(false)
          } finally {
            setIsRepairingConsistency(false)
          }
        }}
      />
    </>
  )
}
