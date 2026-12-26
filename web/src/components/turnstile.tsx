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
import { useEffect, useEffectEvent, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { Alert, AlertDescription } from '@/components/ui/alert'

declare global {
  interface Window {
    turnstile?: {
      render: (
        element: HTMLElement,
        options: Record<string, unknown>
      ) => string | undefined
      remove: (widgetId: string) => void
    }
  }
}

interface TurnstileProps {
  siteKey: string
  onVerify: (token: string) => void
  onExpire: () => void
  className?: string
}

export function Turnstile(props: TurnstileProps) {
  const { t } = useTranslation()
  const [failed, setFailed] = useState(false)
  const ref = useRef<HTMLDivElement | null>(null)
  const verify = useEffectEvent(props.onVerify)
  const expire = useEffectEvent(props.onExpire)

  useEffect(() => {
    const element = ref.current
    if (!props.siteKey || failed || !element) return

    let active = true
    let widgetId: string | undefined
    const invalidate = () => {
      if (active) expire()
    }
    const onLoadError = () => setFailed(true)
    let script = document.querySelector<HTMLScriptElement>('#cf-turnstile')
    const render = () => {
      if (!active) return
      if (!window.turnstile) {
        script?.remove()
        setFailed(true)
        return
      }
      try {
        widgetId = window.turnstile.render(element, {
          sitekey: props.siteKey,
          callback: (token: string) => {
            if (active) verify(token)
          },
          'error-callback': invalidate,
          'expired-callback': invalidate,
        })
        if (widgetId === undefined) setFailed(true)
      } catch {
        setFailed(true)
      }
    }

    // The SDK is shared, but each mount must subscribe to an in-flight load.
    if (window.turnstile) {
      render()
    } else {
      if (!script) {
        script = document.createElement('script')
        script.id = 'cf-turnstile'
        script.src =
          'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit'
        script.async = true
        script.defer = true
        script.addEventListener('error', () => script?.remove(), { once: true })
      }
      script.addEventListener('load', render, { once: true })
      script.addEventListener('error', onLoadError, { once: true })
      if (!script.isConnected) document.head.appendChild(script)
    }

    return () => {
      active = false
      script?.removeEventListener('load', render)
      script?.removeEventListener('error', onLoadError)
      if (widgetId !== undefined) window.turnstile?.remove(widgetId)
    }
  }, [props.siteKey, failed])

  if (!props.siteKey) {
    return (
      <Alert variant='destructive'>
        <AlertDescription>
          {t('Turnstile is enabled but site key is empty.')}
        </AlertDescription>
      </Alert>
    )
  }

  if (failed) {
    return (
      <ErrorState
        className='min-h-0 p-2'
        title={t('Verification failed. Please try again.')}
        onRetry={() => setFailed(false)}
      />
    )
  }

  return <div ref={ref} className={props.className} />
}
