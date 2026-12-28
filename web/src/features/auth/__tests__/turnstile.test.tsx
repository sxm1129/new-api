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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, expect, test, vi } from 'vitest'

import { Turnstile } from '@/components/turnstile'
import { STATUS_QUERY_KEY } from '@/lib/status-query'

import { ForgotPasswordForm } from '../forgot-password/components/forgot-password-form'
import { SignUpForm } from '../sign-up/components/sign-up-form'

type Challenge = {
  callback: (token: string) => void
  'expired-callback': () => void
  'error-callback': () => void
}

function installWidget() {
  const sdk = {
    render: vi.fn((_element: HTMLElement, _options: Challenge) => 'widget'),
    remove: vi.fn(),
  }
  vi.stubGlobal('turnstile', sdk)
  return sdk
}

afterEach(() => {
  cleanup()
  document.querySelector('#cf-turnstile')?.remove()
  vi.unstubAllGlobals()
})

test('a replacement widget initializes when the shared script finishes loading after navigation', () => {
  const first = render(
    <Turnstile siteKey='first' onVerify={vi.fn()} onExpire={vi.fn()} />
  )
  first.unmount()
  const onVerify = vi.fn()
  const second = render(
    <Turnstile siteKey='second' onVerify={onVerify} onExpire={vi.fn()} />
  )
  const scripts = document.querySelectorAll('#cf-turnstile')
  expect(scripts).toHaveLength(1)
  const sdk = installWidget()
  fireEvent.load(scripts[0])
  expect(sdk.render).toHaveBeenCalledExactlyOnceWith(
    second.container.firstElementChild,
    expect.objectContaining({ sitekey: 'second' })
  )
  sdk.render.mock.calls[0][1].callback('current')
  expect(onVerify).toHaveBeenCalledWith('current')
})

test('updating callbacks keeps the challenge and removed widgets cannot verify a later form', () => {
  const sdk = installWidget()
  const oldVerify = vi.fn()
  const currentVerify = vi.fn()
  const view = render(
    <Turnstile siteKey='a' onVerify={oldVerify} onExpire={vi.fn()} />
  )
  const challenge = sdk.render.mock.calls[0][1]
  view.rerender(
    <Turnstile siteKey='a' onVerify={currentVerify} onExpire={vi.fn()} />
  )
  expect(sdk.render).toHaveBeenCalledTimes(1)
  challenge.callback('valid')
  expect(oldVerify).not.toHaveBeenCalled()
  expect(currentVerify).toHaveBeenCalledWith('valid')
  view.unmount()
  expect(sdk.remove).toHaveBeenCalledWith('widget')
  challenge.callback('late')
  expect(currentVerify).toHaveBeenCalledTimes(1)
})

test.each([
  ['Create account', SignUpForm],
  ['Send reset email', ForgotPasswordForm],
] as const)(
  '%s requires fresh verification after expiry or a widget error',
  async (label, Form) => {
    const sdk = installWidget()
    const client = new QueryClient()
    client.setQueryData(STATUS_QUERY_KEY, {
      turnstile_check: true,
      turnstile_site_key: 'site',
    })
    const router = createRouter({
      routeTree: createRootRoute({ component: () => <Form /> }),
      history: createMemoryHistory({ initialEntries: ['/'] }),
    })
    render(
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    )
    const submit = await screen.findByRole('button', { name: label })
    expect(submit).toBeDisabled()
    const challenge = sdk.render.mock.calls[0][1]
    act(() => challenge.callback('valid'))
    expect(submit).toBeEnabled()
    act(() => challenge['expired-callback']())
    expect(submit).toBeDisabled()
    act(() => challenge.callback('renewed'))
    expect(submit).toBeEnabled()
    act(() => challenge['error-callback']())
    expect(submit).toBeDisabled()
  }
)

test('a failed script load or widget setup can be retried without approving the challenge', () => {
  const onVerify = vi.fn()
  render(<Turnstile siteKey='a' onVerify={onVerify} onExpire={vi.fn()} />)
  const script = document.querySelector('#cf-turnstile')
  expect(script).toBeInstanceOf(HTMLScriptElement)
  if (script) fireEvent.error(script)
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  const retryScript = document.querySelector('#cf-turnstile')
  expect(retryScript).not.toBe(script)
  const sdk = installWidget()
  sdk.render.mockImplementationOnce(() => {
    throw new Error('Unavailable')
  })
  if (retryScript) fireEvent.load(retryScript)
  expect(onVerify).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  sdk.render.mock.calls[1][1].callback('verified')
  expect(onVerify).toHaveBeenCalledExactlyOnceWith('verified')
})
