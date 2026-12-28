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
import { cleanup, render, screen } from '@testing-library/react'
import { afterEach, describe, expect, test } from 'vitest'

import { Dialog } from '../dialog'

afterEach(() => {
  cleanup()
})

describe('Dialog layout contracts', () => {
  test('reserves right header padding for the close button while preserving viewport scroll fallback on outer content', async () => {
    render(
      <Dialog
        open
        onOpenChange={() => undefined}
        title='A very long dialog title that must not overlap the close button'
      >
        <div>Body content</div>
      </Dialog>
    )

    const dialog = await screen.findByRole('dialog')
    const header = dialog.querySelector('[data-slot="dialog-header"]')

    expect(dialog).toHaveClass('overflow-x-hidden', 'overflow-y-auto')
    expect(header).toHaveClass('pr-8')
  })

  test('omits pr-8 on DialogHeader when showCloseButton is false', async () => {
    render(
      <Dialog
        open
        onOpenChange={() => undefined}
        showCloseButton={false}
        title='Dialog without close button'
      >
        <div>Body content</div>
      </Dialog>
    )

    const dialog = await screen.findByRole('dialog')
    const header = dialog.querySelector('[data-slot="dialog-header"]')

    expect(header).not.toHaveClass('pr-8')
  })
})
