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
import { isAxiosError } from 'axios'
import { ChevronLeft, ChevronRight, Search, Trash2 } from 'lucide-react'
import { useEffect, useId, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Dialog } from '@/components/dialog'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { useIsMobile } from '@/hooks/use-mobile'
import { getLobeIcon } from '@/lib/lobe-icon'
import { createServerError, getServerMessage } from '@/lib/server-error-message'

import { deleteModels, getUnusedModels } from '../../api'
import { modelsQueryKeys } from '../../lib'
import { invalidateVendorData } from '../../vendor-api'

const PAGE_SIZE = 50
const DELETE_BATCH_SIZE = 500

class PartialBatchDeleteError extends Error {
  deletedCount: number

  constructor(message: string, deletedCount: number) {
    super(message)
    this.name = 'PartialBatchDeleteError'
    this.deletedCount = deletedCount
  }
}

function extractMutationErrorMessage(error: unknown, fallback: string): string {
  if (isAxiosError(error)) {
    return getServerMessage(error.response?.data) || error.message || fallback
  }
  if (error instanceof Error && error.message) {
    return error.message
  }
  return fallback
}

type UnusedModelsCleanupDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
}

export function UnusedModelsCleanupDialog(
  props: UnusedModelsCleanupDialogProps
) {
  const { t } = useTranslation()
  const isMobile = useIsMobile()
  const queryClient = useQueryClient()
  const includeLockedId = useId()

  const [includeLocked, setIncludeLocked] = useState(false)
  const [searchTerm, setSearchTerm] = useState('')
  const [currentPage, setCurrentPage] = useState(1)
  const [selectedIdSet, setSelectedIdSet] = useState<Set<number>>(new Set())
  const [confirmOpen, setConfirmOpen] = useState(false)
  const selectionInitializedRef = useRef(false)

  const { data, isLoading, isFetching, isError, error, refetch } = useQuery({
    queryKey: modelsQueryKeys.unused(includeLocked),
    queryFn: async () => {
      const response = await getUnusedModels(includeLocked)
      if (!response.success) {
        throw createServerError(response, t('Operation failed'))
      }
      return response.data
    },
    enabled: props.open,
    staleTime: 0,
    refetchOnMount: 'always',
  })

  const items = useMemo(() => data?.items ?? [], [data?.items])
  const lockedSkipped = data?.locked_skipped ?? 0
  const ruleSkipped = data?.rule_skipped ?? 0

  const filteredItems = useMemo(() => {
    const keyword = searchTerm.trim().toLowerCase()
    if (!keyword) {
      return items
    }
    return items.filter(
      (item) =>
        item.model_name.toLowerCase().includes(keyword) ||
        (item.vendor_name ?? '').toLowerCase().includes(keyword)
    )
  }, [items, searchTerm])

  const selectedItems = useMemo(
    () => items.filter((item) => selectedIdSet.has(item.id)),
    [items, selectedIdSet]
  )

  const selectedIds = useMemo(
    () => selectedItems.map((item) => item.id),
    [selectedItems]
  )

  const selectedLockedCount = useMemo(
    () => selectedItems.filter((item) => item.sync_official === 0).length,
    [selectedItems]
  )

  const filteredSelectedCount = useMemo(
    () => filteredItems.filter((item) => selectedIdSet.has(item.id)).length,
    [filteredItems, selectedIdSet]
  )

  const hiddenSelectedCount = selectedIds.length - filteredSelectedCount

  const totalPages =
    filteredItems.length === 0
      ? 1
      : Math.ceil(filteredItems.length / Math.max(1, PAGE_SIZE))

  useEffect(() => {
    if (currentPage > totalPages) {
      // eslint-disable-next-line react-hooks/set-state-in-effect
      setCurrentPage(Math.max(1, totalPages))
    }
  }, [currentPage, totalPages])

  const paginatedItems = useMemo(() => {
    const start = (currentPage - 1) * PAGE_SIZE
    return filteredItems.slice(start, start + PAGE_SIZE)
  }, [filteredItems, currentPage])

  const allFilteredSelected =
    filteredItems.length > 0 && filteredSelectedCount === filteredItems.length
  const someFilteredSelected =
    filteredSelectedCount > 0 && filteredSelectedCount < filteredItems.length

  const toggleItem = (id: number, checked: boolean) => {
    setSelectedIdSet((prev) => {
      const next = new Set(prev)
      if (checked) {
        next.add(id)
      } else {
        next.delete(id)
      }
      return next
    })
  }

  const toggleAllFiltered = (checked: boolean) => {
    setSelectedIdSet((prev) => {
      const next = new Set(prev)
      for (const item of filteredItems) {
        if (checked) {
          next.add(item.id)
        } else {
          next.delete(item.id)
        }
      }
      return next
    })
  }

  const deleteMutation = useMutation({
    mutationFn: async (ids: number[]) => {
      let deletedTotal = 0
      for (let i = 0; i < ids.length; i += DELETE_BATCH_SIZE) {
        const batch = ids.slice(i, i + DELETE_BATCH_SIZE)
        try {
          const response = await deleteModels(batch, false, false, true)
          if (!response.success) {
            throw createServerError(response, t('Failed to delete model'))
          }
          deletedTotal += response.data.deleted_count
        } catch (err) {
          if (deletedTotal > 0) {
            const msg = extractMutationErrorMessage(
              err,
              t('Failed to delete model')
            )
            throw new PartialBatchDeleteError(msg, deletedTotal)
          }
          throw err
        }
      }
      return deletedTotal
    },
    onSuccess: async (deletedTotal) => {
      setConfirmOpen(false)
      await invalidateVendorData(queryClient)
      await queryClient.invalidateQueries({ queryKey: modelsQueryKeys.all })
      toast.success(
        t('Successfully deleted {{count}} model(s)', { count: deletedTotal })
      )
      setSelectedIdSet(new Set())
      props.onOpenChange(false)
    },
    onError: async (err) => {
      setConfirmOpen(false)
      // Always refresh the unused list on failure (covers chunk-1 concurrent drift too)
      // while preserving `selectedIdSet` so user exclusions are never silently wiped.
      if (err instanceof PartialBatchDeleteError && err.deletedCount > 0) {
        await invalidateVendorData(queryClient)
        await queryClient.invalidateQueries({ queryKey: modelsQueryKeys.all })
      } else {
        await queryClient.invalidateQueries({
          queryKey: modelsQueryKeys.unused(includeLocked),
        })
      }
    },
  })

  const { reset: resetDeleteMutation } = deleteMutation

  useEffect(() => {
    if (props.open) {
      selectionInitializedRef.current = false
      // eslint-disable-next-line react-hooks/set-state-in-effect
      setSearchTerm('')
      setCurrentPage(1)
      setIncludeLocked(false)
      setSelectedIdSet(new Set())
      setConfirmOpen(false)
      resetDeleteMutation()
    }
  }, [props.open, resetDeleteMutation])

  // Default to selecting ONLY unlocked items once per dialog session after fresh fetch settles.
  // Runs AFTER the open-reset effect so cached data on reopen is never wiped or initialized prematurely.
  // Toggling `includeLocked` never auto-selects locked models or wipes manual choices.
  useEffect(() => {
    if (!props.open || !data || isFetching || selectionInitializedRef.current) {
      return
    }
    selectionInitializedRef.current = true
    const unlockedIds = new Set<number>()
    for (const item of data.items) {
      if (item.sync_official !== 0) {
        unlockedIds.add(item.id)
      }
    }
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setSelectedIdSet(unlockedIds)
  }, [props.open, data, isFetching])

  let mutationError = ''
  if (deleteMutation.isError) {
    if (deleteMutation.error instanceof PartialBatchDeleteError) {
      mutationError = t(
        'Deleted {{count}} model(s) before an error occurred: {{error}}',
        {
          count: deleteMutation.error.deletedCount,
          error: deleteMutation.error.message,
        }
      )
    } else {
      mutationError = extractMutationErrorMessage(
        deleteMutation.error,
        t('Failed to delete model')
      )
    }
  }

  const isDeleteDisabled =
    deleteMutation.isPending ||
    isLoading ||
    isFetching ||
    isError ||
    selectedIds.length === 0

  const isFiltered = searchTerm.trim().length > 0

  return (
    <>
      <Dialog
        open={props.open}
        onOpenChange={(nextOpen) => {
          if (!nextOpen && deleteMutation.isPending) {
            return
          }
          props.onOpenChange(nextOpen)
        }}
        title={t('Clean Unused Metadata')}
        description={t(
          'Remove persisted metadata records that are not configured on any channel (including disabled channels).'
        )}
        contentClassName='flex max-h-[min(85dvh,var(--dialog-available-height))] max-w-2xl flex-col gap-3 p-4'
        headerClassName='flex-shrink-0 text-start'
        contentHeight='min(76vh, 760px)'
        bodyClassName='flex h-full min-h-0 flex-col gap-3'
        initialFocus={!isMobile}
        footer={
          <div className='flex w-full flex-wrap items-center justify-between gap-3'>
            <span className='text-muted-foreground text-xs'>
              {t(
                'Only metadata records are deleted. Channel configurations and pricing are not modified.'
              )}
            </span>
            <div className='flex shrink-0 items-center gap-2'>
              <Button
                variant='outline'
                disabled={deleteMutation.isPending}
                onClick={() => props.onOpenChange(false)}
              >
                {t('Cancel')}
              </Button>
              <Button
                variant='destructive'
                disabled={isDeleteDisabled}
                onClick={() => setConfirmOpen(true)}
              >
                <Trash2 className='h-4 w-4' aria-hidden='true' />
                {t('Delete {{count}} selected', { count: selectedIds.length })}
              </Button>
            </div>
          </div>
        }
      >
        <div className='flex flex-shrink-0 flex-wrap items-center justify-between gap-3'>
          <div className='flex items-center gap-2'>
            <Checkbox
              id={includeLockedId}
              checked={includeLocked}
              disabled={deleteMutation.isPending}
              onCheckedChange={(checked) => {
                setIncludeLocked(checked === true)
                setCurrentPage(1)
              }}
            />
            <Label htmlFor={includeLockedId} className='cursor-pointer text-sm'>
              {t('Include locked local models')}
            </Label>
          </div>
          <div className='relative w-56'>
            <Search
              className='text-muted-foreground pointer-events-none absolute top-1/2 left-3 h-4 w-4 -translate-y-1/2'
              aria-hidden='true'
            />
            <Input
              value={searchTerm}
              disabled={deleteMutation.isPending}
              onChange={(event) => {
                setSearchTerm(event.target.value)
                setCurrentPage(1)
              }}
              placeholder={t('Search models...')}
              className='pl-9'
              aria-label={t('Search unused models')}
            />
          </div>
        </div>

        {!isError &&
          (lockedSkipped > 0 || ruleSkipped > 0 || hiddenSelectedCount > 0) && (
            <div className='text-muted-foreground flex flex-shrink-0 flex-wrap gap-2 text-xs'>
              {lockedSkipped > 0 && (
                <Badge variant='secondary'>
                  {t('{{count}} locked model(s) protected', {
                    count: lockedSkipped,
                  })}
                </Badge>
              )}
              {ruleSkipped > 0 && (
                <Badge variant='secondary'>
                  {t('{{count}} matching rule(s) protected', {
                    count: ruleSkipped,
                  })}
                </Badge>
              )}
              {hiddenSelectedCount > 0 && (
                <Badge variant='outline'>
                  {t('{{count}} selected outside current filter', {
                    count: hiddenSelectedCount,
                  })}
                </Badge>
              )}
            </div>
          )}

        {deleteMutation.isError && (
          <p role='alert' className='text-destructive flex-shrink-0 text-sm'>
            {mutationError || t('Failed to delete model')}
          </p>
        )}

        {isLoading && <LoadingState />}
        {isError && (
          <ErrorState
            description={error.message}
            onRetry={() => void refetch()}
          />
        )}
        {!isLoading && !isError && items.length === 0 && (
          <EmptyState
            className='min-h-40 p-6'
            title={t('No unused metadata found')}
            description={t(
              'All persisted metadata records are referenced by at least one channel.'
            )}
          />
        )}
        {!isLoading && !isError && items.length > 0 && (
          <div className='flex min-h-0 flex-1 flex-col rounded-lg border'>
            <div className='bg-muted/40 flex flex-shrink-0 flex-wrap items-center justify-between gap-2 border-b px-3 py-2 text-sm'>
              <div className='flex items-center gap-3'>
                <label className='flex cursor-pointer items-center gap-2'>
                  <Checkbox
                    checked={allFilteredSelected}
                    indeterminate={someFilteredSelected}
                    disabled={
                      deleteMutation.isPending || filteredItems.length === 0
                    }
                    aria-label={t('Select all unused models')}
                    onCheckedChange={(checked) =>
                      toggleAllFiltered(checked === true)
                    }
                  />
                  <span>
                    {isFiltered
                      ? t('{{selected}} of {{total}} matching selected', {
                          selected: filteredSelectedCount,
                          total: filteredItems.length,
                        })
                      : t('{{selected}} of {{total}} selected', {
                          selected: selectedIds.length,
                          total: items.length,
                        })}
                  </span>
                </label>
                {selectedIds.length > 0 && (
                  <Button
                    type='button'
                    variant='ghost'
                    size='sm'
                    className='h-6 px-2 text-xs'
                    disabled={deleteMutation.isPending}
                    onClick={() => setSelectedIdSet(new Set())}
                  >
                    {t('Clear selection')}
                  </Button>
                )}
              </div>
              <span className='text-muted-foreground text-xs'>
                {t('Page {{current}} of {{total}}', {
                  current: currentPage,
                  total: totalPages,
                })}
              </span>
            </div>

            {filteredItems.length === 0 ? (
              <EmptyState
                className='min-h-36 p-4'
                title={t('No matches found')}
                description={t(
                  'Try adjusting your search to locate an unused model.'
                )}
              />
            ) : (
              <div className='min-h-0 flex-1 divide-y overflow-y-auto'>
                {paginatedItems.map((item) => {
                  const checked = selectedIdSet.has(item.id)
                  return (
                    <div
                      key={item.id}
                      className='hover:bg-muted/30 flex items-center justify-between gap-3 px-3 py-2'
                    >
                      <div className='flex min-w-0 items-center gap-2.5'>
                        <Checkbox
                          checked={checked}
                          disabled={deleteMutation.isPending}
                          aria-label={t('Select {{name}}', {
                            name: item.model_name,
                          })}
                          onCheckedChange={(next) =>
                            toggleItem(item.id, next === true)
                          }
                        />
                        <span className='flex size-5 shrink-0 items-center justify-center'>
                          {getLobeIcon(item.icon || item.model_name[0], 18)}
                        </span>
                        <span className='truncate font-mono text-sm'>
                          {item.model_name}
                        </span>
                      </div>
                      <div className='flex shrink-0 items-center gap-1.5'>
                        {item.vendor_name && (
                          <Badge variant='outline'>{item.vendor_name}</Badge>
                        )}
                        {item.sync_official === 0 && (
                          <Badge variant='secondary'>{t('Keep local')}</Badge>
                        )}
                      </div>
                    </div>
                  )
                })}
              </div>
            )}

            {totalPages > 1 && (
              <div className='bg-muted/40 flex flex-shrink-0 items-center justify-end gap-2 border-t px-3 py-2'>
                <Button
                  variant='outline'
                  size='icon'
                  className='h-8 w-8'
                  onClick={() =>
                    setCurrentPage((prev) => Math.max(1, prev - 1))
                  }
                  disabled={deleteMutation.isPending || currentPage === 1}
                  aria-label={t('Previous page')}
                >
                  <ChevronLeft className='h-4 w-4' />
                </Button>
                <Button
                  variant='outline'
                  size='icon'
                  className='h-8 w-8'
                  onClick={() =>
                    setCurrentPage((prev) => Math.min(totalPages, prev + 1))
                  }
                  disabled={
                    deleteMutation.isPending || currentPage === totalPages
                  }
                  aria-label={t('Next page')}
                >
                  <ChevronRight className='h-4 w-4' />
                </Button>
              </div>
            )}
          </div>
        )}
      </Dialog>

      <ConfirmDialog
        open={confirmOpen}
        onOpenChange={(nextOpen) => {
          if (!nextOpen && deleteMutation.isPending) {
            return
          }
          setConfirmOpen(nextOpen)
        }}
        title={t('Confirm Unused Metadata Cleanup')}
        desc={t(
          'Delete {{count}} unused metadata record(s)? Channel configurations and model pricing will not be modified.',
          { count: selectedIds.length }
        )}
        confirmText={t('Delete')}
        destructive
        isLoading={deleteMutation.isPending}
        disabled={selectedIds.length === 0}
        handleConfirm={() => deleteMutation.mutate(selectedIds)}
      >
        {selectedLockedCount > 0 && (
          <p className='text-destructive text-sm'>
            {t(
              'Warning: {{count}} locked local model(s) are included in this selection.',
              { count: selectedLockedCount }
            )}
          </p>
        )}
      </ConfirmDialog>
    </>
  )
}
