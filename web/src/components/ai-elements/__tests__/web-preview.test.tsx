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
import { render, screen } from '@testing-library/react'
import { userEvent } from '@testing-library/user-event'
import { expect, test } from 'vitest'

import { WebPreview, WebPreviewBody, WebPreviewConsole } from '../web-preview'

test('a scripted preview stays isolated from its parent and sends no referrer', () => {
  render(
    <WebPreview defaultUrl='/preview'>
      <WebPreviewBody />
    </WebPreview>
  )
  const preview = screen.getByTitle('Preview')
  expect(preview).toHaveAttribute('src', '/preview')
  expect(preview.getAttribute('sandbox')?.split(' ')).toContain('allow-scripts')
  expect(preview.getAttribute('sandbox')?.split(' ')).not.toContain(
    'allow-same-origin'
  )
  expect(preview).toHaveAttribute('referrerpolicy', 'no-referrer')
})

test('a log entry keeps its identity when another log with the same timestamp is prepended', async () => {
  const user = userEvent.setup()
  const event = {
    level: 'warn' as const,
    message: 'Waiting',
    timestamp: new Date(0),
  }
  const view = render(
    <WebPreview>
      <WebPreviewConsole logs={[event]} />
    </WebPreview>
  )
  await user.click(screen.getByRole('button', { name: 'Console' }))
  const row = await screen.findByText('Waiting')
  view.rerender(
    <WebPreview>
      <WebPreviewConsole
        logs={[{ ...event, message: 'Connecting' }, event, { ...event }]}
      />
    </WebPreview>
  )
  const repeated = screen.getAllByText('Waiting')
  expect(repeated).toHaveLength(2)
  expect(repeated[0]).toBe(row)
})
