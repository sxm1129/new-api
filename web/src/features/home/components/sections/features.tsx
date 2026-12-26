/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.
*/
import {
  Zap,
  ShieldCheck,
  Scale,
  GitBranch,
  Layers,
  Coins,
  Cpu,
  Lock,
} from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { GlassCard } from '../glass-card'

export function Features() {
  const { t } = useTranslation()

  const mainFeatures = [
    {
      id: 'smart-routing',
      title: t('Smart Routing & Automatic Failover'),
      desc: t(
        'Real-time health probing, multi-upstream load balancing, and instant circuit breaking to guarantee zero client connection drops.'
      ),
      icon: <GitBranch className='size-5 text-blue-500' />,
      tag: t('Reliability'),
      visual: (
        <div className='text-muted-foreground mt-5 flex flex-col gap-2 font-mono text-xs'>
          <div className='border-border/40 bg-muted/20 flex items-center justify-between rounded-lg border px-3 py-2'>
            <span className='text-foreground flex items-center gap-2 font-medium'>
              <span className='size-2 rounded-full bg-emerald-500' />
              {t('Primary: OpenAI US-East')}
            </span>
            <span className='text-[11px] text-emerald-500'>
              {t('100% Healthy')}
            </span>
          </div>
          <div className='border-border/40 bg-muted/20 flex items-center justify-between rounded-lg border px-3 py-2'>
            <span className='text-foreground flex items-center gap-2 font-medium'>
              <span className='size-2 rounded-full bg-blue-500' />
              {t('Backup: Claude EU-Central')}
            </span>
            <span className='text-[11px] text-blue-500'>
              {t('Hot Standby')}
            </span>
          </div>
        </div>
      ),
      span: 'lg:col-span-7',
    },
    {
      id: 'enterprise-security',
      title: t('Credential Vault & RBAC Security'),
      desc: t(
        'Hardware-level passkey authentication, fine-grained model permissions, IP whitelisting, and per-token quota ceilings.'
      ),
      icon: <Lock className='size-5 text-emerald-500' />,
      tag: t('Security'),
      visual: (
        <div className='mt-5 flex items-center justify-center p-2'>
          <div className='flex items-center gap-3 rounded-xl border border-emerald-500/30 bg-emerald-500/[0.06] px-4 py-3'>
            <ShieldCheck className='size-6 text-emerald-500' />
            <div className='font-mono text-xs'>
              <div className='text-foreground font-semibold'>
                {t('Encrypted Key Vault')}
              </div>
              <div className='text-muted-foreground text-[11px]'>
                {t('Zero-leakage upstream proxy')}
              </div>
            </div>
          </div>
        </div>
      ),
      span: 'lg:col-span-5',
    },
    {
      id: 'metering',
      title: t('Deterministic Tiered Metering'),
      desc: t(
        'Multi-tier dynamic pricing expressions, separate prompt cache accounting, and millisecond-accurate usage reconciliation.'
      ),
      icon: <Coins className='size-5 text-amber-500' />,
      tag: t('Billing Engine'),
      visual: (
        <div className='border-border/40 mt-5 rounded-lg border bg-zinc-950 p-3 font-mono text-[11.5px] text-zinc-300'>
          <div className='mb-1 text-zinc-500'>
            {`// ${t('Dynamic Expression Settlement')}`}
          </div>
          <div className='text-amber-400'>
            len &lt;= 272k ? tier(&quot;standard&quot;, p * 4 + cr * 0.4 + c *
            20)
          </div>
        </div>
      ),
      span: 'lg:col-span-5',
    },
    {
      id: 'protocol-parity',
      title: t('Universal Protocol Normalization'),
      desc: t(
        'Seamless bidirectional conversion across OpenAI, Anthropic, Gemini, and custom local open-source reasoning endpoints.'
      ),
      icon: <Layers className='size-5 text-purple-500' />,
      tag: t('Protocol Engine'),
      visual: (
        <div className='mt-5 grid grid-cols-2 gap-2 font-mono text-xs'>
          <div className='border-border/40 bg-muted/20 text-foreground rounded-lg border p-2.5 text-center font-medium'>
            OpenAI Responses
          </div>
          <div className='border-border/40 bg-muted/20 text-foreground rounded-lg border p-2.5 text-center font-medium'>
            Anthropic Messages
          </div>
        </div>
      ),
      span: 'lg:col-span-7',
    },
  ]

  const highlights = [
    {
      icon: <Zap className='size-4 text-blue-500' />,
      title: t('Sub-millisecond Latency'),
      desc: t(
        'High-performance Go routing core with negligible dispatch delay.'
      ),
    },
    {
      icon: <Scale className='size-4 text-emerald-500' />,
      title: t('Dynamic Load Balancing'),
      desc: t(
        'Intelligent weight distribution across multi-cloud provider pools.'
      ),
    },
    {
      icon: <Cpu className='size-4 text-purple-500' />,
      title: t('High-Concurrency Readiness'),
      desc: t(
        'Battle-tested architecture ready for large-scale enterprise production.'
      ),
    },
  ]

  return (
    <section className='relative z-10 mx-auto max-w-7xl px-6 py-16 md:py-24'>
      <div className='mx-auto mb-12 max-w-2xl text-center md:mb-16'>
        <div className='border-border/60 bg-muted/30 text-muted-foreground mb-3 inline-flex items-center gap-1.5 rounded-full border px-3 py-1 font-mono text-xs font-medium'>
          {t('Architecture & Capabilities')}
        </div>
        <h2 className='text-foreground text-3xl font-extrabold tracking-tight md:text-4xl'>
          {t('Engineered for Mission-Critical AI Workloads')}
        </h2>
        <p className='text-muted-foreground mt-4 text-base leading-relaxed'>
          {t(
            'Everything you need to orchestrate, route, secure, and monitor production AI inference across diverse model providers.'
          )}
        </p>
      </div>

      {/* Main 4 Bento Cards */}
      <div className='grid grid-cols-1 gap-4 lg:grid-cols-12 lg:gap-6'>
        {mainFeatures.map((item) => (
          <GlassCard
            key={item.id}
            interactive
            className={`flex flex-col justify-between p-6 ${item.span}`}
          >
            <div>
              <div className='mb-4 flex items-center justify-between'>
                <div className='border-border/50 bg-muted/30 flex size-10 items-center justify-center rounded-xl border'>
                  {item.icon}
                </div>
                <span className='border-border/50 bg-muted/20 text-muted-foreground rounded-full border px-2.5 py-0.5 font-mono text-[10px] font-semibold uppercase'>
                  {item.tag}
                </span>
              </div>
              <h3 className='text-foreground text-lg font-bold tracking-tight'>
                {item.title}
              </h3>
              <p className='text-muted-foreground mt-2 text-sm leading-relaxed'>
                {item.desc}
              </p>
            </div>
            {item.visual}
          </GlassCard>
        ))}
      </div>

      {/* Highlights Strip */}
      <div className='mt-6 grid grid-cols-1 gap-4 md:grid-cols-3'>
        {highlights.map((h) => (
          <GlassCard key={h.title} className='p-5'>
            <div className='mb-2 flex items-center gap-3'>
              <div className='border-border/50 bg-muted/20 flex size-8 shrink-0 items-center justify-center rounded-lg border'>
                {h.icon}
              </div>
              <h4 className='text-foreground text-sm font-semibold'>
                {h.title}
              </h4>
            </div>
            <p className='text-muted-foreground pl-11 text-xs leading-relaxed'>
              {h.desc}
            </p>
          </GlassCard>
        ))}
      </div>
    </section>
  )
}
