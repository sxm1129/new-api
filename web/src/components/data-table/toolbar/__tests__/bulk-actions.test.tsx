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
import {
  createTable,
  getCoreRowModel,
  type RowSelectionState,
  type TableState,
} from '@tanstack/react-table'
import { fireEvent, render, screen } from '@testing-library/react'
import { createInstance } from 'i18next'
import { useMemo, useState } from 'react'
import { I18nextProvider, initReactI18next } from 'react-i18next'
import { describe, expect, test } from 'vitest'

import { Button } from '@/components/ui/button'
import { TooltipProvider } from '@/components/ui/tooltip'

import { DataTableBulkActions } from '../bulk-actions'

const sampleRows = [{ id: '1' }, { id: '2' }, { id: '3' }]

async function createTestI18n(lng = 'en') {
  const instance = createInstance()
  await instance.use(initReactI18next).init({
    lng,
    fallbackLng: 'en',
    resources: {
      en: {
        translation: {
          '{{count}} selected': '{{count}} selected',
        },
      },
      zh: {
        translation: {
          '{{count}} selected': '已选择 {{count}} 项',
        },
      },
    },
  })
  return instance
}

function BulkActionsFixture(props: {
  entityName: string
  initialSelection?: RowSelectionState
}) {
  const [rowSelection, setRowSelection] = useState<RowSelectionState>(
    props.initialSelection ?? { '0': true, '1': true }
  )
  const table = useMemo(() => {
    const instance = createTable({
      data: sampleRows,
      columns: [{ accessorKey: 'id' }],
      getCoreRowModel: getCoreRowModel(),
      enableRowSelection: true,
      state: {} as TableState,
      onStateChange: () => undefined,
      renderFallbackValue: null,
      onRowSelectionChange: setRowSelection,
    })
    instance.setOptions((prev) => ({
      ...prev,
      state: {
        ...instance.initialState,
        rowSelection,
      },
    }))
    return instance
  }, [rowSelection])

  return (
    <TooltipProvider>
      <DataTableBulkActions table={table} entityName={props.entityName}>
        <Button type='button' disabled>
          Disabled Action
        </Button>
        <Button type='button' aria-disabled='true'>
          Aria Disabled Action
        </Button>
        <Button type='button'>Enable Selected</Button>
        <Button type='button'>Delete Selected</Button>
      </DataTableBulkActions>
    </TooltipProvider>
  )
}

describe('DataTableBulkActions', () => {
  test('renders localized selection count without appending English plural s to entityName', async () => {
    const testI18n = await createTestI18n('zh')

    render(
      <I18nextProvider i18n={testI18n}>
        <BulkActionsFixture entityName='entry' />
      </I18nextProvider>
    )

    const desc = document.querySelector('#bulk-actions-description')
    expect(desc?.textContent).toContain('已选择 2 项')
    expect(desc?.textContent).not.toContain('entrys')
  })

  test('navigates only enabled buttons with ArrowRight/ArrowLeft/Home/End and clears selection on Escape', async () => {
    const testI18n = await createTestI18n('en')

    render(
      <I18nextProvider i18n={testI18n}>
        <BulkActionsFixture entityName='channel' />
      </I18nextProvider>
    )

    const toolbar = screen.getByRole('toolbar')
    const clearButton = screen.getByRole('button', { name: 'Clear selection' })
    const enableButton = screen.getByRole('button', { name: 'Enable Selected' })
    const deleteButton = screen.getByRole('button', { name: 'Delete Selected' })

    // When focus is on the toolbar container itself (currentIndex === -1), ArrowRight focuses the first enabled button.
    toolbar.focus()
    fireEvent.keyDown(toolbar, { key: 'ArrowRight' })
    expect(document.activeElement).toBe(clearButton)

    // Next ArrowRight skips both disabled and aria-disabled buttons.
    fireEvent.keyDown(toolbar, { key: 'ArrowRight' })
    expect(document.activeElement).toBe(enableButton)

    fireEvent.keyDown(toolbar, { key: 'ArrowRight' })
    expect(document.activeElement).toBe(deleteButton)

    // Wraps around to first enabled button.
    fireEvent.keyDown(toolbar, { key: 'ArrowRight' })
    expect(document.activeElement).toBe(clearButton)

    // ArrowLeft from index 0 wraps to last enabled button.
    fireEvent.keyDown(toolbar, { key: 'ArrowLeft' })
    expect(document.activeElement).toBe(deleteButton)

    // Home and End jump to first and last enabled buttons.
    fireEvent.keyDown(toolbar, { key: 'Home' })
    expect(document.activeElement).toBe(clearButton)
    fireEvent.keyDown(toolbar, { key: 'End' })
    expect(document.activeElement).toBe(deleteButton)

    // Escape clears row selection and unmounts toolbar.
    fireEvent.keyDown(toolbar, { key: 'Escape' })
    expect(screen.queryByRole('toolbar')).not.toBeInTheDocument()
  })
})
