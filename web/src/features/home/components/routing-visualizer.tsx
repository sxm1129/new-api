/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.
*/
import { Cpu, ShieldCheck, Zap } from 'lucide-react'
import { useState, useEffect } from 'react'
import { useTranslation } from 'react-i18next'

import { Badge } from '@/components/ui/badge'
import { cn } from '@/lib/utils'

import { GlassCard } from './glass-card'

interface UpstreamNode {
  id: string
  name: string
  providerKey: string
  latency: number
  status: 'healthy' | 'routing'
  trafficPercent: number
  p99: number
}

const NODES: UpstreamNode[] = [
  {
    id: 'node-openai',
    name: 'gpt-5.6 / gpt-4o',
    providerKey: 'OpenAI Cluster',
    latency: 18,
    status: 'routing',
    trafficPercent: 42,
    p99: 178,
  },
  {
    id: 'node-claude',
    name: 'claude-3-7-sonnet',
    providerKey: 'Anthropic Fabric',
    latency: 22,
    status: 'healthy',
    trafficPercent: 36,
    p99: 162,
  },
  {
    id: 'node-deepseek',
    name: 'deepseek-r1 / v3',
    providerKey: 'High-Throughput Pool',
    latency: 12,
    status: 'healthy',
    trafficPercent: 22,
    p99: 89,
  },
]

const DEMO_THROUGHPUT_SERIES = [148, 164, 156, 174, 162, 151] as const

export function RoutingVisualizer() {
  const { t } = useTranslation()
  const [activeTab, setActiveTab] = useState<'stream' | 'metrics' | 'request'>(
    'stream'
  )
  const [activeNodeIndex, setActiveNodeIndex] = useState(0)
  const [throughputTick, setThroughputTick] = useState(0)

  useEffect(() => {
    if (
      typeof window !== 'undefined' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches
    ) {
      return
    }
    const timer = setInterval(() => {
      setActiveNodeIndex((prev) => (prev + 1) % NODES.length)
      setThroughputTick((prev) => (prev + 1) % DEMO_THROUGHPUT_SERIES.length)
    }, 2800)
    return () => clearInterval(timer)
  }, [])

  const currentNode = NODES[activeNodeIndex]
  const tokensStreamed = DEMO_THROUGHPUT_SERIES[throughputTick]

  return (
    <GlassCard glow className='w-full max-w-2xl overflow-hidden p-0'>
      {/* Top Bar: Gateway Live Telemetry */}
      <div className='border-border/40 bg-muted/20 flex items-center justify-between border-b px-4 py-3 dark:border-white/[0.06] dark:bg-white/[0.02]'>
        <div className='flex items-center gap-2'>
          <span className='relative flex size-2' aria-hidden='true'>
            <span className='absolute inline-flex h-full w-full animate-ping rounded-full bg-emerald-400 opacity-75 motion-reduce:animate-none' />
            <span className='relative inline-flex size-2 rounded-full bg-emerald-500' />
          </span>
          <span className='text-foreground/90 font-mono text-xs font-medium tracking-tight'>
            {t('LFMaas Intelligent Routing Fabric')}
          </span>
        </div>
        <div className='text-muted-foreground flex items-center gap-2 font-mono text-[11px]'>
          <span className='bg-background/60 border-border/40 hidden items-center gap-1 rounded border px-2 py-0.5 sm:inline-flex'>
            <Zap className='size-3 text-amber-500' aria-hidden='true' />
            {t('14ms Gateway Overhead')}
          </span>
          <Badge
            variant='outline'
            className='h-5 border-emerald-500/30 bg-emerald-500/10 text-[10px] text-emerald-600 dark:text-emerald-400'
          >
            {t('Active')}
          </Badge>
        </div>
      </div>

      {/* Main Visualizer Body */}
      <div className='space-y-4 p-5'>
        {/* Dynamic Topology Dispatch Lanes */}
        <div className='grid gap-2.5 sm:grid-cols-3'>
          {NODES.map((node, idx) => {
            const isSelected = idx === activeNodeIndex
            return (
              <button
                key={node.id}
                type='button'
                aria-pressed={isSelected}
                onClick={() => setActiveNodeIndex(idx)}
                className={cn(
                  'group relative w-full cursor-pointer rounded-xl border p-3 text-left transition-all duration-300 focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none',
                  isSelected
                    ? 'border-primary/50 bg-primary/[0.04] dark:bg-primary/[0.08] shadow-xs'
                    : 'border-border/40 bg-muted/10 hover:border-border/80 hover:bg-muted/25 dark:border-white/[0.06]'
                )}
              >
                <div className='mb-1.5 flex items-center justify-between'>
                  <span className='text-muted-foreground font-mono text-[10px] tracking-wider uppercase'>
                    {t(node.providerKey)}
                  </span>
                  <div
                    aria-hidden='true'
                    className={`size-1.5 rounded-full ${isSelected ? 'bg-primary animate-pulse motion-reduce:animate-none' : 'bg-muted-foreground/40'}`}
                  />
                </div>
                <div className='text-foreground truncate font-mono text-xs font-semibold'>
                  {node.name}
                </div>
                <div className='text-muted-foreground mt-2.5 flex items-center justify-between font-mono text-[11px]'>
                  <span>P99 {node.p99}ms</span>
                  <span className='text-foreground/80 font-semibold'>
                    {t('{{percent}}% Load', { percent: node.trafficPercent })}
                  </span>
                </div>
                {isSelected && (
                  <div className='via-primary absolute right-4 -bottom-px left-4 h-0.5 bg-gradient-to-r from-transparent to-transparent' />
                )}
              </button>
            )
          })}
        </div>

        {/* Live Execution & Pipeline Console */}
        <div className='border-border/40 rounded-xl border bg-zinc-950 p-4 font-mono text-xs text-zinc-300 shadow-inner dark:border-white/[0.06]'>
          <div className='mb-3 flex items-center justify-between border-b border-zinc-800 pb-2.5 text-[11px] text-zinc-400'>
            <div className='flex items-center gap-2'>
              <button
                type='button'
                aria-pressed={activeTab === 'stream'}
                onClick={() => setActiveTab('stream')}
                className={`cursor-pointer transition-colors ${activeTab === 'stream' ? 'font-semibold text-zinc-100' : 'hover:text-zinc-300'}`}
              >
                {t('Live Token Stream')}
              </button>
              <span className='text-zinc-700' aria-hidden='true'>
                /
              </span>
              <button
                type='button'
                aria-pressed={activeTab === 'metrics'}
                onClick={() => setActiveTab('metrics')}
                className={`cursor-pointer transition-colors ${activeTab === 'metrics' ? 'font-semibold text-zinc-100' : 'hover:text-zinc-300'}`}
              >
                {t('Zero-Downtime Failover')}
              </button>
            </div>
            <span className='text-[10px] text-zinc-500'>
              SSE Protocol · HTTP/2
            </span>
          </div>

          {activeTab === 'stream' ? (
            <div className='space-y-2 text-[11.5px] leading-relaxed'>
              <div className='flex items-center gap-2 text-zinc-500'>
                <span className='text-emerald-400'>POST</span>
                <span>/v1/chat/completions</span>
                <span className='ml-auto text-zinc-600'>
                  upstream &rarr; {currentNode.name}
                </span>
              </div>
              <div className='border-l border-zinc-800 pl-2 text-zinc-400'>
                <span className='text-amber-300/90'>data:</span>{' '}
                &#123;&quot;id&quot;: &quot;chatcmpl-lfmaas-{activeNodeIndex}
                &quot;, &quot;model&quot;: &quot;{currentNode.name}&quot;,
                &quot;delta&quot;: &#123;&quot;content&quot;: &quot;
                {t('Optimizing enterprise inference at scale...')}
                &quot;&#125;&#125;
              </div>
              <div className='flex items-center justify-between border-t border-zinc-900 pt-2 text-[10px] text-zinc-500'>
                <span className='flex items-center gap-1.5'>
                  <Cpu className='text-primary size-3' aria-hidden='true' />
                  {t('Streaming Throughput:')}{' '}
                  <strong className='font-normal text-zinc-300'>
                    {t('{{count}} tokens/sec', { count: tokensStreamed })}
                  </strong>
                </span>
                <span className='flex items-center gap-1 text-emerald-400'>
                  <ShieldCheck className='size-3' aria-hidden='true' />
                  {t('Deterministic Metering Active')}
                </span>
              </div>
            </div>
          ) : (
            <div className='space-y-2 text-[11.5px] leading-relaxed'>
              <div className='text-zinc-400'>
                <span className='text-blue-400'>[{t('Health Probe')}]</span>{' '}
                {t('Continuous synthetic probing across 3 cloud regions')}
              </div>
              <div className='text-zinc-400'>
                <span className='text-emerald-400'>
                  [{t('Circuit Breaker')}]
                </span>{' '}
                {t(
                  'Error rate < 0.01% · Automatic seamless upstream failover enabled'
                )}
              </div>
              <div className='flex items-center justify-between border-t border-zinc-900 pt-2 text-[10px] text-zinc-500'>
                <span>{t('Zero client connection drops')}</span>
                <span className='text-zinc-400'>{t('SLA Target: 99.99%')}</span>
              </div>
            </div>
          )}
        </div>
      </div>
    </GlassCard>
  )
}
