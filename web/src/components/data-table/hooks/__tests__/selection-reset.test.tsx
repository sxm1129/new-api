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
import type {
  ColumnDef,
  ColumnFiltersState,
  PaginationState,
  RowSelectionState,
  SortingState,
} from '@tanstack/react-table'
import { act, renderHook } from '@testing-library/react'
import { describe, expect, test } from 'vitest'

import { useDataTable } from '../use-data-table'

type Item = { id: number; name: string }

const columns: ColumnDef<Item, unknown>[] = [{ accessorKey: 'name' }]

const page1: Item[] = [
  { id: 101, name: 'Row 101' },
  { id: 102, name: 'Row 102' },
]

const page2: Item[] = [
  { id: 201, name: 'Row 201' },
  { id: 202, name: 'Row 202' },
]

describe('useDataTable manual pagination/filtering rowSelection reset', () => {
  test('uses getRowId and resets rowSelection when pagination or filters change without resetting on mount or unrelated renders', () => {
    type Props = {
      data: Item[]
      pagination: PaginationState
      globalFilter: string
      columnFilters: ColumnFiltersState
      initialRowSelection?: RowSelectionState
    }

    const { result, rerender } = renderHook(
      (props: Props) =>
        useDataTable({
          data: props.data,
          columns,
          getRowId: (row) => String(row.id),
          enableRowSelection: true,
          manualPagination: true,
          manualFiltering: true,
          totalCount: 4,
          pagination: props.pagination,
          globalFilter: props.globalFilter,
          columnFilters: props.columnFilters,
          initialRowSelection: props.initialRowSelection,
        }),
      {
        initialProps: {
          data: page1,
          pagination: { pageIndex: 0, pageSize: 2 },
          globalFilter: '',
          columnFilters: [] as ColumnFiltersState,
          initialRowSelection: { '101': true },
        },
      }
    )

    // Never resets initial selection on mount.
    expect(result.current.table.getState().rowSelection).toEqual({
      '101': true,
    })
    expect(
      result.current.table
        .getSelectedRowModel()
        .rows.map((row) => row.original.id)
    ).toEqual([101])

    // Unrelated re-render with a fresh identical columnFilters array keeps selection intact.
    rerender({
      data: [...page1],
      pagination: { pageIndex: 0, pageSize: 2 },
      globalFilter: '',
      columnFilters: [],
      initialRowSelection: { '101': true },
    })
    expect(result.current.table.getState().rowSelection).toEqual({
      '101': true,
    })

    // Switching from page 1 to page 2 clears selection so page 2 row 0 is NOT selected.
    rerender({
      data: page2,
      pagination: { pageIndex: 1, pageSize: 2 },
      globalFilter: '',
      columnFilters: [],
    })
    expect(result.current.table.getState().rowSelection).toEqual({})
    expect(result.current.table.getSelectedRowModel().rows).toHaveLength(0)

    // Select a row on page 2, then change globalFilter -> clears selection.
    act(() => {
      result.current.table.getRowModel().rows[0].toggleSelected(true)
    })
    expect(result.current.table.getState().rowSelection).toEqual({
      '201': true,
    })

    rerender({
      data: page2,
      pagination: { pageIndex: 1, pageSize: 2 },
      globalFilter: 'alpha',
      columnFilters: [],
    })
    expect(result.current.table.getState().rowSelection).toEqual({})

    // Select again, then change columnFilters -> clears selection.
    act(() => {
      result.current.table.getRowModel().rows[1].toggleSelected(true)
    })
    expect(result.current.table.getState().rowSelection).toEqual({
      '202': true,
    })

    rerender({
      data: page2,
      pagination: { pageIndex: 1, pageSize: 2 },
      globalFilter: 'alpha',
      columnFilters: [{ id: 'name', value: ['Row 202'] }],
    })
    expect(result.current.table.getState().rowSelection).toEqual({})

    // Select again, then change pageSize -> clears selection.
    act(() => {
      result.current.table.getRowModel().rows[0].toggleSelected(true)
    })
    expect(result.current.table.getState().rowSelection).toEqual({
      '201': true,
    })

    rerender({
      data: page2,
      pagination: { pageIndex: 1, pageSize: 10 },
      globalFilter: 'alpha',
      columnFilters: [{ id: 'name', value: ['Row 202'] }],
    })
    expect(result.current.table.getState().rowSelection).toEqual({})
  })

  test('resets rowSelection when sorting changes under manualSorting', () => {
    type Props = {
      sorting: SortingState
    }

    const { result, rerender } = renderHook(
      (props: Props) =>
        useDataTable({
          data: page1,
          columns,
          getRowId: (row) => String(row.id),
          enableRowSelection: true,
          manualSorting: true,
          sorting: props.sorting,
        }),
      {
        initialProps: {
          sorting: [{ id: 'name', desc: false }],
        },
      }
    )

    act(() => {
      result.current.table.getRowModel().rows[0].toggleSelected(true)
    })
    expect(result.current.table.getState().rowSelection).toEqual({
      '101': true,
    })

    // Fresh array with identical sorting keeps selection intact.
    rerender({ sorting: [{ id: 'name', desc: false }] })
    expect(result.current.table.getState().rowSelection).toEqual({
      '101': true,
    })

    // Changing sort direction clears selection.
    rerender({ sorting: [{ id: 'name', desc: true }] })
    expect(result.current.table.getState().rowSelection).toEqual({})
  })

  test('preserves multi-page rowSelection on client-side tables when manual modes are disabled', () => {
    const allItems = [...page1, ...page2]
    const { result } = renderHook(() =>
      useDataTable({
        data: allItems,
        columns,
        getRowId: (row) => String(row.id),
        enableRowSelection: true,
        manualPagination: false,
        manualFiltering: false,
        manualSorting: false,
        initialPagination: { pageIndex: 0, pageSize: 2 },
      })
    )

    act(() => {
      result.current.table.getRowModel().rows[0].toggleSelected(true)
    })
    expect(result.current.table.getState().rowSelection).toEqual({
      '101': true,
    })

    act(() => {
      result.current.table.nextPage()
    })
    expect(result.current.table.getState().pagination.pageIndex).toBe(1)
    expect(result.current.table.getState().rowSelection).toEqual({
      '101': true,
    })
    expect(
      result.current.table
        .getSelectedRowModel()
        .rows.map((row) => row.original.id)
    ).toEqual([101])
  })
})
