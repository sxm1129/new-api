/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.
*/
import { Settings2, Zap, LineChart } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { GlassCard } from '../glass-card'

export function HowItWorks() {
  const { t } = useTranslation()

  const steps = [
    {
      num: '01',
      title: t('Configure Endpoints'),
      desc: t(
        'Bind multi-cloud upstream channels, set routing weights, and define custom token pricing rules in seconds.'
      ),
      icon: <Settings2 className='size-6 text-blue-500' strokeWidth={1.8} />,
    },
    {
      num: '02',
      title: t('Connect Seamlessly'),
      desc: t(
        'Switch your application API baseURL with 100% protocol compatibility across OpenAI, Claude, and local models.'
      ),
      icon: <Zap className='size-6 text-amber-500' strokeWidth={1.8} />,
    },
    {
      num: '03',
      title: t('Observe & Scale'),
      desc: t(
        'Real-time token telemetry, millisecond latency metrics, and automated fault failover without service interruption.'
      ),
      icon: <LineChart className='size-6 text-emerald-500' strokeWidth={1.8} />,
    },
  ]

  return (
    <section className='border-border/40 relative z-10 border-t px-6 py-16 md:py-24'>
      <div className='mx-auto max-w-7xl'>
        <div className='mx-auto mb-12 max-w-2xl text-center md:mb-16'>
          <div className='border-border/60 bg-muted/30 text-muted-foreground mb-3 inline-flex items-center gap-1.5 rounded-full border px-3 py-1 font-mono text-xs font-medium'>
            {t('Workflow Pipeline')}
          </div>
          <h2 className='text-foreground text-3xl font-extrabold tracking-tight md:text-4xl'>
            {t('Three Steps to Production Readiness')}
          </h2>
          <p className='text-muted-foreground mt-3 text-base leading-relaxed'>
            {t(
              'Zero code changes to your application layer. Start routing enterprise inference immediately.'
            )}
          </p>
        </div>

        <div className='grid gap-6 md:grid-cols-3'>
          {steps.map((step) => (
            <GlassCard
              key={step.num}
              interactive
              className='relative flex flex-col items-start p-7'
            >
              <div className='mb-6 flex w-full items-center justify-between'>
                <div className='border-border/50 bg-muted/30 flex size-12 items-center justify-center rounded-xl border'>
                  {step.icon}
                </div>
                <span className='text-muted-foreground/30 font-mono text-2xl font-extrabold'>
                  {step.num}
                </span>
              </div>
              <h3 className='text-foreground mb-2.5 text-lg font-bold tracking-tight'>
                {step.title}
              </h3>
              <p className='text-muted-foreground text-sm leading-relaxed'>
                {step.desc}
              </p>
            </GlassCard>
          ))}
        </div>
      </div>
    </section>
  )
}
