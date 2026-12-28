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
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  DEFAULT_CURRENCY_CONFIG,
  useSystemConfigStore,
} from '@/stores/system-config-store'

import { UserQuotaDialog } from '../user-quota-dialog'

const adjustUserQuotaMock = vi.fn()

vi.mock('../../api', () => ({
  adjustUserQuota: (...args: unknown[]) => adjustUserQuotaMock(...args),
}))

describe('UserQuotaDialog fund-safety guards', () => {
  beforeEach(() => {
    adjustUserQuotaMock.mockReset()
    adjustUserQuotaMock.mockResolvedValue({ success: true })
    useSystemConfigStore
      .getState()
      .setConfig({ currency: { ...DEFAULT_CURRENCY_CONFIG } })
  })

  afterEach(() => {
    cleanup()
    useSystemConfigStore
      .getState()
      .setConfig({ currency: { ...DEFAULT_CURRENCY_CONFIG } })
  })

  it('blocks empty submit in override mode and requires explicit 0 to zero balance', async () => {
    const user = userEvent.setup()
    const onOpenChange = vi.fn()
    const onSuccess = vi.fn()

    render(
      <UserQuotaDialog
        open
        onOpenChange={onOpenChange}
        userId={42}
        currentQuota={5_000_000}
        onSuccess={onSuccess}
      />
    )

    await user.click(screen.getByRole('button', { name: 'Override' }))

    const confirmBtn = screen.getByRole('button', { name: 'Confirm' })
    expect(confirmBtn).toBeDisabled()
    expect(screen.queryByText(/→/)).not.toBeInTheDocument()

    // Pressing Enter on an empty override input must not zero the balance.
    const input = screen.getByLabelText(/Amount/)
    await user.type(input, '{Enter}')
    expect(adjustUserQuotaMock).not.toHaveBeenCalled()

    // Explicitly typing 0 enables submission and overrides to 0.
    await user.type(input, '0')
    expect(confirmBtn).toBeEnabled()
    await user.click(confirmBtn)

    await waitFor(() => {
      expect(adjustUserQuotaMock).toHaveBeenCalledWith({
        id: 42,
        action: 'add_quota',
        mode: 'override',
        value: 0,
      })
    })
  })

  it('rejects negative input in add and subtract modes instead of flipping sign', async () => {
    const user = userEvent.setup()

    render(
      <UserQuotaDialog
        open
        onOpenChange={vi.fn()}
        userId={7}
        currentQuota={1_000_000}
        onSuccess={vi.fn()}
      />
    )

    const input = screen.getByLabelText(/Amount/)
    const confirmBtn = screen.getByRole('button', { name: 'Confirm' })

    await user.type(input, '-50')
    expect(confirmBtn).toBeDisabled()
    expect(
      screen.getByText('Amount must be greater than 0')
    ).toBeInTheDocument()
    expect(adjustUserQuotaMock).not.toHaveBeenCalled()

    await user.click(screen.getByRole('button', { name: 'Subtract' }))
    await user.type(input, '-10')
    expect(confirmBtn).toBeDisabled()
    expect(
      screen.getByText('Amount must be greater than 0')
    ).toBeInTheDocument()
    expect(adjustUserQuotaMock).not.toHaveBeenCalled()
  })

  it('resets mode and amount when switching target userId', async () => {
    const user = userEvent.setup()

    const { rerender } = render(
      <UserQuotaDialog
        open
        onOpenChange={vi.fn()}
        userId={1}
        currentQuota={500_000}
        onSuccess={vi.fn()}
      />
    )

    await user.click(screen.getByRole('button', { name: 'Override' }))
    const input = screen.getByLabelText(/Amount/)
    await user.type(input, '0')
    expect(input).toHaveValue('0')

    rerender(
      <UserQuotaDialog
        open
        onOpenChange={vi.fn()}
        userId={2}
        currentQuota={2_000_000}
        onSuccess={vi.fn()}
      />
    )

    expect(screen.getByLabelText(/Amount/)).toHaveValue('')
    expect(screen.getByRole('button', { name: 'Confirm' })).toBeDisabled()
  })

  it('prevents concurrent double-submit and locks input while request is in flight', async () => {
    const user = userEvent.setup()
    let resolveReq!: (value: { success: boolean }) => void
    adjustUserQuotaMock.mockImplementationOnce(
      () =>
        new Promise<{ success: boolean }>((resolve) => {
          resolveReq = resolve
        })
    )

    render(
      <UserQuotaDialog
        open
        onOpenChange={vi.fn()}
        userId={9}
        currentQuota={1_000_000}
        onSuccess={vi.fn()}
      />
    )

    const input = screen.getByLabelText(/Amount/)
    await user.type(input, '10')
    await user.type(input, '{Enter}{Enter}')

    expect(adjustUserQuotaMock).toHaveBeenCalledTimes(1)
    expect(input).toBeDisabled()

    resolveReq({ success: true })
    await waitFor(() => {
      expect(input).not.toBeDisabled()
    })
  })
})
