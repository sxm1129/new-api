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
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { AxiosError, AxiosHeaders } from 'axios'
import { createInstance, type i18n } from 'i18next'
import type { ReactNode } from 'react'
import { I18nextProvider } from 'react-i18next'
import { toast } from 'sonner'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { ProviderFormDialog } from '../components/provider-form-dialog'
import { ProviderTable } from '../components/provider-table'
import type { CustomOAuthProvider } from '../types'

const baseProvider: CustomOAuthProvider = {
  id: 42,
  name: 'Corp SSO',
  slug: 'corp-sso',
  icon: 'openid',
  enabled: true,
  client_id: 'client-id',
  client_secret: '',
  authorization_endpoint: 'https://idp.example.com/authorize',
  token_endpoint: 'https://idp.example.com/token',
  user_info_endpoint: 'https://idp.example.com/userinfo',
  scopes: 'openid email',
  user_id_field: 'sub',
  username_field: 'login',
  display_name_field: 'full_name',
  email_field: 'mail',
  well_known: '',
  auth_style: 0,
  access_policy: '',
  access_denied_message: '',
}

let testI18n: i18n
let unhandledRejections: unknown[] = []

function onUnhandledRejection(reason: unknown) {
  unhandledRejections.push(reason)
}

function renderWithProviders(ui: ReactNode) {
  const client = new QueryClient({
    defaultOptions: { mutations: { retry: false } },
  })
  return render(
    <I18nextProvider i18n={testI18n}>
      <QueryClientProvider client={client}>{ui}</QueryClientProvider>
    </I18nextProvider>
  )
}

function createServer500Error() {
  return new AxiosError(
    'Request failed with status code 500',
    AxiosError.ERR_BAD_RESPONSE,
    undefined,
    undefined,
    {
      status: 500,
      statusText: 'Internal Server Error',
      headers: {},
      config: { headers: new AxiosHeaders() },
      data: { success: false, message: 'Internal failure' },
    }
  )
}

beforeEach(async () => {
  testI18n = createInstance()
  await testI18n.init({
    lng: 'en',
    fallbackLng: 'en',
    resources: { en: { translation: {} } },
    interpolation: { escapeValue: false },
  })
  unhandledRejections = []
  process.on('unhandledRejection', onUnhandledRejection)
})

afterEach(() => {
  process.off('unhandledRejection', onUnhandledRejection)
  vi.restoreAllMocks()
})

describe('Custom OAuth components', () => {
  it('sends explicit empty strings when optional fields are cleared', async () => {
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({
      data: { success: true, data: baseProvider },
    })
    const onOpenChange = vi.fn()
    const user = userEvent.setup()

    renderWithProviders(
      <ProviderFormDialog
        open
        onOpenChange={onOpenChange}
        provider={baseProvider}
        serverAddress='https://gateway.example.com'
      />
    )

    await user.clear(screen.getByLabelText('Scopes'))
    await user.clear(screen.getByLabelText('Username Field'))
    await user.clear(screen.getByLabelText('Display Name Field'))
    await user.clear(screen.getByLabelText('Email Field'))
    await user.click(screen.getByRole('button', { name: 'Update Provider' }))

    await waitFor(() => expect(putSpy).toHaveBeenCalledTimes(1))
    expect(putSpy).toHaveBeenCalledWith(
      '/api/custom-oauth-provider/42',
      expect.objectContaining({
        scopes: '',
        username_field: '',
        display_name_field: '',
        email_field: '',
      })
    )
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('catches HTTP 500 on provider save without unhandled rejection', async () => {
    vi.spyOn(api, 'put').mockRejectedValue(createServer500Error())
    const errorToast = vi.spyOn(toast, 'error').mockImplementation(() => '')
    const onOpenChange = vi.fn()
    const user = userEvent.setup()

    renderWithProviders(
      <ProviderFormDialog
        open
        onOpenChange={onOpenChange}
        provider={baseProvider}
        serverAddress='https://gateway.example.com'
      />
    )

    await user.click(screen.getByRole('button', { name: 'Update Provider' }))

    await waitFor(() => expect(errorToast).toHaveBeenCalledTimes(1))
    // Flush a macrotask so Node can emit any unhandledRejection from onSubmit.
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
    expect(unhandledRejections).toEqual([])
  })

  it('catches HTTP 500 on provider delete without unhandled rejection', async () => {
    vi.spyOn(api, 'delete').mockRejectedValue(createServer500Error())
    const errorToast = vi.spyOn(toast, 'error').mockImplementation(() => '')
    const user = userEvent.setup()

    renderWithProviders(
      <ProviderTable
        providers={[baseProvider]}
        onEdit={vi.fn()}
        onCreate={vi.fn()}
      />
    )

    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(screen.getByRole('menuitem', { name: 'Delete' }))
    await user.click(screen.getByRole('button', { name: 'Delete' }))

    await waitFor(() => expect(errorToast).toHaveBeenCalledTimes(1))
    // Flush a macrotask so Node can emit any unhandledRejection from onSubmit.
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(screen.getByText('Delete Provider')).toBeInTheDocument()
    expect(unhandledRejections).toEqual([])
  })

  it('keeps delete confirm dialog open when API returns success false', async () => {
    vi.spyOn(api, 'delete').mockResolvedValue({
      data: { success: false, message: 'Cannot delete' },
    })
    const errorToast = vi.spyOn(toast, 'error').mockImplementation(() => '')
    const user = userEvent.setup()

    renderWithProviders(
      <ProviderTable
        providers={[baseProvider]}
        onEdit={vi.fn()}
        onCreate={vi.fn()}
      />
    )

    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(screen.getByRole('menuitem', { name: 'Delete' }))
    await user.click(screen.getByRole('button', { name: 'Delete' }))

    await waitFor(() => expect(errorToast).toHaveBeenCalledTimes(1))
    expect(screen.getByText('Delete Provider')).toBeInTheDocument()
    expect(unhandledRejections).toEqual([])
  })
})
