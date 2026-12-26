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
import { ArrowRight, Search } from 'lucide-react'
import { useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { CopyButton } from '@/components/copy-button'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from '@/components/ui/popover'
import { ScrollArea } from '@/components/ui/scroll-area'
import { getLobeIcon } from '@/lib/lobe-icon'
import { resolveModelProvider } from '@/lib/model-provider'
import { cn } from '@/lib/utils'

import { parseChannelModelMapping } from '../lib/channel-display'

export interface ChannelModelsPreviewProps {
  models: string[]
  modelMapping?: string | null
  maxVisible?: number
  className?: string
  /** Optional compact summary-only trigger (e.g. supplier header). */
  summaryOnly?: boolean
  /** Optional cross-view drill-down callback when clicking a model chip. */
  onModelClick?: (modelName: string) => void
}

function ModelVendorMiniIcon(props: { modelName: string }) {
  const provider = resolveModelProvider(props.modelName)
  if (!provider) {
    return null
  }
  return (
    <span className='inline-flex shrink-0 items-center' aria-hidden='true'>
      {getLobeIcon(provider.icon, 13)}
    </span>
  )
}

export function ChannelModelsPreview(props: ChannelModelsPreviewProps) {
  const { t } = useTranslation()
  const [open, setOpen] = useState(false)
  const [query, setQuery] = useState('')

  const maxVisible = props.maxVisible ?? 3
  const mapping = useMemo(
    () => parseChannelModelMapping(props.modelMapping),
    [props.modelMapping]
  )

  const filteredModels = useMemo(() => {
    const kw = query.trim().toLowerCase()
    if (!kw) {
      return props.models
    }
    return props.models.filter((modelName) => {
      if (modelName.toLowerCase().includes(kw)) {
        return true
      }
      const upstream = mapping[modelName]
      return Boolean(upstream && upstream.toLowerCase().includes(kw))
    })
  }, [props.models, query, mapping])

  if (props.models.length === 0) {
    return <span className='text-muted-foreground text-xs'>-</span>
  }

  const visibleModels = props.summaryOnly
    ? []
    : props.models.slice(0, maxVisible)
  const remainingCount = Math.max(0, props.models.length - visibleModels.length)

  return (
    <div
      className={cn('flex flex-wrap items-center gap-1', props.className)}
      onClick={(e) => e.stopPropagation()}
    >
      {visibleModels.map((modelName) => {
        const mapped = mapping[modelName]
        const onModelClick = props.onModelClick
        if (onModelClick) {
          return (
            <Badge
              key={modelName}
              variant='outline'
              render={
                <button type='button' onClick={() => onModelClick(modelName)} />
              }
              className='bg-muted/40 hover:border-primary/50 hover:text-primary h-5 max-w-[180px] cursor-pointer gap-1 px-1.5 font-mono text-[11px] font-normal transition-colors'
              title={
                mapped
                  ? `${modelName} → ${mapped}`
                  : t('View routing for {{model}}', { model: modelName })
              }
            >
              <ModelVendorMiniIcon modelName={modelName} />
              <span className='truncate'>{modelName}</span>
            </Badge>
          )
        }
        return (
          <Badge
            key={modelName}
            variant='outline'
            className='bg-muted/40 h-5 max-w-[180px] gap-1 px-1.5 font-mono text-[11px] font-normal'
            title={mapped ? `${modelName} → ${mapped}` : modelName}
          >
            <ModelVendorMiniIcon modelName={modelName} />
            <span className='truncate'>{modelName}</span>
          </Badge>
        )
      })}

      {(props.summaryOnly || remainingCount > 0) && (
        <Popover
          open={open}
          onOpenChange={(nextOpen) => {
            setOpen(nextOpen)
            if (!nextOpen) {
              setQuery('')
            }
          }}
        >
          <PopoverTrigger
            render={
              <Button
                type='button'
                variant='outline'
                size='sm'
                className='text-muted-foreground hover:text-foreground h-5 px-1.5 text-[11px] font-medium'
              />
            }
          >
            {props.summaryOnly
              ? t('{{count}} models', { count: props.models.length })
              : t('+{{count}} more', { count: remainingCount })}
          </PopoverTrigger>
          <PopoverContent align='start' className='w-80 p-3 sm:w-96'>
            <div className='space-y-2.5'>
              <div className='flex items-center justify-between gap-2'>
                <span className='text-xs font-semibold'>
                  {t('Supported Models ({{count}})', {
                    count: props.models.length,
                  })}
                </span>
              </div>
              {props.models.length > 5 && (
                <div className='relative'>
                  <Search
                    className='text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2'
                    aria-hidden='true'
                  />
                  <Input
                    value={query}
                    onChange={(e) => setQuery(e.target.value)}
                    placeholder={t('Filter models...')}
                    className='h-8 pl-8 text-xs'
                  />
                </div>
              )}
              <ScrollArea className='max-h-64 pr-2'>
                {filteredModels.length === 0 ? (
                  <p className='text-muted-foreground py-4 text-center text-xs'>
                    {t('No matching models')}
                  </p>
                ) : (
                  <ul className='space-y-1'>
                    {filteredModels.map((modelName) => {
                      const upstream = mapping[modelName]
                      const hasRedirect =
                        Boolean(upstream) && upstream !== modelName
                      const onModelClick = props.onModelClick
                      const modelLabelContent = (
                        <>
                          <div className='flex min-w-0 items-center gap-1.5'>
                            <ModelVendorMiniIcon modelName={modelName} />
                            <span className='truncate font-mono text-xs'>
                              {modelName}
                            </span>
                          </div>
                          {hasRedirect && (
                            <div className='text-muted-foreground flex min-w-0 items-center gap-1 pl-4 font-mono text-[11px]'>
                              <ArrowRight
                                className='size-3 shrink-0'
                                aria-hidden='true'
                              />
                              <span className='truncate'>{upstream}</span>
                            </div>
                          )}
                        </>
                      )
                      return (
                        <li
                          key={modelName}
                          className='hover:bg-muted/60 flex items-center justify-between gap-2 rounded-md px-2 py-1'
                        >
                          {onModelClick ? (
                            <button
                              type='button'
                              onClick={() => {
                                setOpen(false)
                                setQuery('')
                                onModelClick(modelName)
                              }}
                              title={t('View routing for {{model}}', {
                                model: modelName,
                              })}
                              className='hover:text-primary focus-visible:ring-ring flex min-w-0 flex-1 cursor-pointer flex-col gap-0.5 rounded-sm text-left transition-colors outline-none focus-visible:ring-2'
                            >
                              {modelLabelContent}
                            </button>
                          ) : (
                            <div className='flex min-w-0 flex-1 flex-col gap-0.5'>
                              {modelLabelContent}
                            </div>
                          )}
                          <CopyButton
                            value={modelName}
                            size='icon'
                            className='size-6'
                            iconClassName='size-3'
                          />
                        </li>
                      )
                    })}
                  </ul>
                )}
              </ScrollArea>
            </div>
          </PopoverContent>
        </Popover>
      )}
    </div>
  )
}
