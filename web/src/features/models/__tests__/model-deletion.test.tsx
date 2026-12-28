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
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'
import { useAuthStore } from '@/stores/auth-store'

import { ModelDeleteDialog } from '../components/dialogs/model-delete-dialog'
import { UnusedModelsCleanupDialog } from '../components/dialogs/unused-models-cleanup-dialog'

const models = [
  { id: 7, model_name: 'example-model', name_rule: 0 },
  { id: 8, model_name: 'another-model', name_rule: 0 },
]
function Fixture(props: { batch?: boolean; onSuccess?: () => void }) {
  const [open, setOpen] = useState(true)
  return (
    <>
      <button type='button' onClick={() => setOpen(true)}>
        Open deletion
      </button>
      {open && (
        <ModelDeleteDialog
          models={props.batch ? models : models.slice(0, 1)}
          onClose={() => setOpen(false)}
          onSuccess={props.onSuccess}
        />
      )}
    </>
  )
}
function mount(batch = false) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  const onSuccess = vi.fn()
  const invalidate = vi.spyOn(client, 'invalidateQueries')
  render(
    <QueryClientProvider client={client}>
      <Fixture batch={batch} onSuccess={onSuccess} />
    </QueryClientProvider>
  )
  return { onSuccess, invalidate }
}
afterEach(() => {
  cleanup()
  useAuthStore.getState().auth.reset()
})

describe('model deletion', () => {
  it('defaults to keeping channels and resets the option after cancelling', async () => {
    const remove = vi.spyOn(api, 'post').mockResolvedValue({
      data: {
        success: true,
        data: { deleted_count: 1, updated_channels: 0 },
      },
    })
    const { onSuccess, invalidate } = mount()
    const user = userEvent.setup()
    expect(
      screen.getByRole('checkbox', { name: 'Also remove from all channels' })
    ).not.toBeChecked()
    await user.click(
      screen.getByRole('checkbox', { name: 'Also remove from all channels' })
    )
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(remove).not.toHaveBeenCalled()
    await user.click(screen.getByRole('button', { name: 'Open deletion' }))
    expect(
      screen.getByRole('checkbox', { name: 'Also remove from all channels' })
    ).not.toBeChecked()
    await user.click(screen.getByRole('button', { name: 'Delete' }))
    await waitFor(() => expect(onSuccess).toHaveBeenCalledOnce())
    expect(remove).toHaveBeenCalledWith('/api/models/7/delete', undefined, {
      params: { remove_from_channels: false, remove_pricing: false },
    })
    expect(invalidate).not.toHaveBeenCalledWith({ queryKey: ['channels'] })
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
  })

  it('submits one batch with channel removal and preserves selection after failure for retry', async () => {
    const post = vi
      .spyOn(api, 'post')
      .mockResolvedValueOnce({
        data: { success: false, message: 'Channel update failed' },
      })
      .mockResolvedValue({
        data: {
          success: true,
          data: { deleted_count: 2, updated_channels: 3 },
        },
      })
    const { onSuccess, invalidate } = mount(true)
    const user = userEvent.setup()
    await user.click(
      screen.getByRole('checkbox', { name: 'Also remove from all channels' })
    )
    await user.click(screen.getByRole('button', { name: 'Delete' }))
    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Channel update failed'
    )
    expect(onSuccess).not.toHaveBeenCalled()
    expect(
      screen.getByRole('checkbox', { name: 'Also remove from all channels' })
    ).toBeChecked()
    await user.click(screen.getByRole('button', { name: 'Delete' }))
    await waitFor(() => expect(onSuccess).toHaveBeenCalledOnce())
    expect(post).toHaveBeenLastCalledWith('/api/models/delete', {
      model_ids: [7, 8],
      remove_from_channels: true,
      remove_pricing: false,
    })
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ['channels'] })
  })

  it('disables dismissal and repeated submission while a single removal is pending', async () => {
    let complete!: (response: unknown) => void
    const remove = vi.spyOn(api, 'post').mockImplementation(
      () =>
        new Promise((resolve) => {
          complete = resolve
        })
    )
    const { onSuccess } = mount()
    const user = userEvent.setup()
    await user.click(
      screen.getByRole('checkbox', { name: 'Also remove from all channels' })
    )
    await user.click(screen.getByRole('button', { name: 'Delete' }))
    expect(screen.getByRole('button', { name: 'Delete' })).toBeDisabled()
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeDisabled()
    expect(
      screen.getByRole('checkbox', { name: 'Also remove from all channels' })
    ).toHaveAttribute('aria-disabled', 'true')
    await user.keyboard('{Escape}')
    expect(screen.getByRole('alertdialog')).toBeVisible()
    expect(remove).toHaveBeenCalledTimes(1)
    expect(remove).toHaveBeenCalledWith('/api/models/7/delete', undefined, {
      params: { remove_from_channels: true, remove_pricing: false },
    })
    complete({
      data: { success: true, data: { deleted_count: 1, updated_channels: 2 } },
    })
    await waitFor(() => expect(onSuccess).toHaveBeenCalledOnce())
  })
})

it('lets a super administrator remove pricing independently of channel removal', async () => {
  useAuthStore.getState().auth.setUser({ id: 1, username: 'root', role: 100 })
  const post = vi.spyOn(api, 'post').mockResolvedValue({
    data: { success: true, data: { deleted_count: 2, updated_channels: 0 } },
  })
  const { onSuccess, invalidate } = mount(true)
  const user = userEvent.setup()
  expect(
    screen.getByRole('checkbox', { name: 'Also remove pricing' })
  ).not.toBeChecked()
  await user.click(
    screen.getByRole('checkbox', { name: 'Also remove pricing' })
  )
  expect(
    screen.getByText(/Built-in pricing may become effective again/)
  ).toBeVisible()
  expect(screen.queryByText(/Pricing will be retained/)).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Delete' }))
  await waitFor(() => expect(onSuccess).toHaveBeenCalledOnce())
  expect(post).toHaveBeenCalledWith('/api/models/delete', {
    model_ids: [7, 8],
    remove_from_channels: false,
    remove_pricing: true,
  })
  expect(invalidate).toHaveBeenCalledWith({
    queryKey: ['model-pricing-config'],
  })
  expect(invalidate).not.toHaveBeenCalledWith({ queryKey: ['channels'] })
})

it('keeps pricing removal unavailable to an ordinary administrator', () => {
  useAuthStore.getState().auth.setUser({ id: 2, username: 'admin', role: 10 })
  mount()
  expect(
    screen.getByRole('checkbox', { name: 'Also remove pricing' })
  ).toHaveAttribute('aria-disabled', 'true')
  expect(
    screen.getByText('Model pricing is managed by a super administrator.')
  ).toBeVisible()
})

it.each([1, 2, 3])(
  'disables channel removal when selection includes matching rule %i',
  (rule) => {
    const client = new QueryClient({
      defaultOptions: { mutations: { retry: false } },
    })
    render(
      <QueryClientProvider client={client}>
        <ModelDeleteDialog
          models={[models[1], { ...models[0], name_rule: rule }]}
          onClose={() => {}}
        />
      </QueryClientProvider>
    )
    expect(
      screen.getByRole('checkbox', { name: /Also remove from all channels/ })
    ).toHaveAttribute('aria-disabled', 'true')
    expect(screen.getByText('Only available for exact matching')).toBeVisible()
  }
)

describe('unused metadata cleanup dialog', () => {
  it('defaults to unlocked items only, requires explicit opt-in for locked models + ConfirmDialog, and deletes in 500-item chunks with only_unused=true', async () => {
    const items = Array.from({ length: 502 }, (_, index) => ({
      id: index + 1,
      model_name: `unused-model-${index + 1}`,
      vendor_id: 1,
      vendor_name: 'OpenAI',
      icon: 'OpenAI',
      sync_official: 1,
      status: 1,
      updated_time: 1734144000,
    }))
    const get = vi.spyOn(api, 'get').mockImplementation(async (_url, cfg) => {
      const params = cfg?.params
      const includeLocked =
        params &&
        typeof params === 'object' &&
        'include_locked' in params &&
        params.include_locked === true
      return {
        data: {
          success: true,
          data: {
            items: includeLocked
              ? [
                  {
                    id: 999,
                    model_name: 'locked-unused',
                    vendor_id: 1,
                    vendor_name: 'OpenAI',
                    icon: 'OpenAI',
                    sync_official: 0,
                    status: 1,
                    updated_time: 1734144000,
                  },
                  ...items,
                ]
              : items,
            total: includeLocked ? 503 : 502,
            locked_skipped: includeLocked ? 0 : 1,
            rule_skipped: 2,
          },
        },
      }
    })
    const post = vi
      .spyOn(api, 'post')
      .mockImplementation(async (_url, payload) => ({
        data: {
          success: true,
          data: {
            deleted_count: (payload as { model_ids: number[] }).model_ids
              .length,
            updated_channels: 0,
          },
        },
      }))

    const onOpenChange = vi.fn()
    const client = new QueryClient({
      defaultOptions: {
        queries: { retry: false },
        mutations: { retry: false },
      },
    })
    render(
      <QueryClientProvider client={client}>
        <UnusedModelsCleanupDialog open onOpenChange={onOpenChange} />
      </QueryClientProvider>
    )
    const user = userEvent.setup()

    expect(await screen.findByText('1 locked model(s) protected')).toBeVisible()
    expect(screen.getByText('2 matching rule(s) protected')).toBeVisible()
    expect(get).toHaveBeenCalledWith('/api/models/unused', {
      params: { include_locked: false },
    })

    // Toggling include_locked must NOT auto-select the locked model
    await user.click(
      screen.getByRole('checkbox', { name: 'Include locked local models' })
    )
    await waitFor(() =>
      expect(get).toHaveBeenCalledWith('/api/models/unused', {
        params: { include_locked: true },
      })
    )
    expect(
      screen.getByRole('button', { name: 'Delete 502 selected' })
    ).toBeEnabled()
    expect(
      screen.getByRole('checkbox', { name: 'Select locked-unused' })
    ).not.toBeChecked()

    // Explicitly opt into the locked model
    await user.click(
      screen.getByRole('checkbox', { name: 'Select locked-unused' })
    )
    expect(
      screen.getByRole('button', { name: 'Delete 503 selected' })
    ).toBeEnabled()

    // Clicking Delete opens ConfirmDialog (no mutation yet) with locked-model warning
    await user.click(
      screen.getByRole('button', { name: 'Delete 503 selected' })
    )
    expect(post).not.toHaveBeenCalled()
    expect(
      await screen.findByText(
        'Warning: 1 locked local model(s) are included in this selection.'
      )
    ).toBeVisible()

    // Confirming triggers chunked deletion with only_unused=true
    await user.click(screen.getByRole('button', { name: 'Delete' }))

    await waitFor(() => expect(post).toHaveBeenCalledTimes(2))
    expect(post).toHaveBeenNthCalledWith(1, '/api/models/delete', {
      model_ids: expect.arrayContaining([999, 1, 499]),
      remove_from_channels: false,
      remove_pricing: false,
      only_unused: true,
    })
    expect(
      (post.mock.calls[0][1] as { model_ids: number[] }).model_ids
    ).toHaveLength(500)
    expect(post).toHaveBeenNthCalledWith(2, '/api/models/delete', {
      model_ids: [500, 501, 502],
      remove_from_channels: false,
      remove_pricing: false,
      only_unused: true,
    })
    expect(onOpenChange).toHaveBeenCalledWith(false)
    client.clear()
  })

  it('shows empty state, search hidden-selection warning, and clear selection cleanly', async () => {
    vi.spyOn(api, 'get')
      .mockResolvedValueOnce({
        data: {
          success: true,
          data: { items: [], total: 0, locked_skipped: 0, rule_skipped: 0 },
        },
      })
      .mockResolvedValueOnce({
        data: {
          success: true,
          data: {
            items: [
              {
                id: 11,
                model_name: 'alpha-unused',
                vendor_id: 1,
                vendor_name: 'OpenAI',
                sync_official: 1,
                status: 1,
                updated_time: 1734144000,
              },
              {
                id: 12,
                model_name: 'beta-unused',
                vendor_id: 2,
                vendor_name: 'Anthropic',
                sync_official: 1,
                status: 1,
                updated_time: 1734144000,
              },
            ],
            total: 2,
            locked_skipped: 0,
            rule_skipped: 0,
          },
        },
      })

    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    const { rerender } = render(
      <QueryClientProvider client={client}>
        <UnusedModelsCleanupDialog open onOpenChange={() => {}} />
      </QueryClientProvider>
    )
    expect(await screen.findByText('No unused metadata found')).toBeVisible()
    expect(
      screen.getByRole('button', { name: 'Delete 0 selected' })
    ).toBeDisabled()

    // Reopen with items to verify search filtering + outside-filter badge + clear selection
    rerender(
      <QueryClientProvider client={client}>
        <UnusedModelsCleanupDialog open={false} onOpenChange={() => {}} />
      </QueryClientProvider>
    )
    rerender(
      <QueryClientProvider client={client}>
        <UnusedModelsCleanupDialog open onOpenChange={() => {}} />
      </QueryClientProvider>
    )
    const user = userEvent.setup()
    expect(await screen.findByText('alpha-unused')).toBeVisible()
    const search = screen.getByRole('textbox', { name: 'Search unused models' })
    await user.type(search, 'beta')
    expect(screen.queryByText('alpha-unused')).not.toBeInTheDocument()
    expect(screen.getByText('beta-unused')).toBeVisible()
    expect(screen.getByText('1 selected outside current filter')).toBeVisible()
    expect(screen.getByText('1 of 1 matching selected')).toBeVisible()

    // Clear selection resets all selections (including hidden ones)
    await user.click(screen.getByRole('button', { name: 'Clear selection' }))
    expect(
      screen.getByRole('button', { name: 'Delete 0 selected' })
    ).toBeDisabled()

    await user.clear(search)
    await user.type(search, 'nomatch-xyz')
    expect(screen.getByText('No matches found')).toBeVisible()
    client.clear()
  })

  it('disables Delete when query fails', async () => {
    vi.spyOn(api, 'get').mockResolvedValue({
      data: { success: false, message: 'Failed to load unused list' },
    })
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    render(
      <QueryClientProvider client={client}>
        <UnusedModelsCleanupDialog open onOpenChange={() => {}} />
      </QueryClientProvider>
    )
    expect(await screen.findByText('Failed to load unused list')).toBeVisible()
    expect(
      screen.getByRole('button', { name: 'Delete 0 selected' })
    ).toBeDisabled()
    client.clear()
  })

  it('preserves user exclusions across partial chunk failure, refreshes cache, allows clean retry, and resets error on reopen', async () => {
    let remaining = Array.from({ length: 503 }, (_, index) => ({
      id: index + 1,
      model_name: `chunk-model-${index + 1}`,
      vendor_id: 1,
      vendor_name: 'OpenAI',
      sync_official: 1,
      status: 1,
      updated_time: 1734144000,
    }))
    vi.spyOn(api, 'get').mockImplementation(async () => ({
      data: {
        success: true,
        data: {
          items: remaining,
          total: remaining.length,
          locked_skipped: 0,
          rule_skipped: 0,
        },
      },
    }))
    let callCount = 0
    const post = vi
      .spyOn(api, 'post')
      .mockImplementation(async (_url, payload) => {
        callCount++
        const ids = (payload as { model_ids: number[] }).model_ids
        if (callCount === 2) {
          return {
            data: { success: false, message: 'Chunk 2 transient error' },
          }
        }
        const idSet = new Set(ids)
        remaining = remaining.filter((item) => !idSet.has(item.id))
        return {
          data: {
            success: true,
            data: { deleted_count: ids.length, updated_channels: 0 },
          },
        }
      })

    const onOpenChange = vi.fn()
    const client = new QueryClient({
      defaultOptions: {
        queries: { retry: false },
        mutations: { retry: false },
      },
    })
    const { rerender } = render(
      <QueryClientProvider client={client}>
        <UnusedModelsCleanupDialog open onOpenChange={onOpenChange} />
      </QueryClientProvider>
    )
    const user = userEvent.setup()

    // User explicitly unchecks chunk-model-1 to KEEP it!
    await user.click(
      await screen.findByRole('checkbox', { name: 'Select chunk-model-1' })
    )
    expect(
      screen.getByRole('button', { name: 'Delete 502 selected' })
    ).toBeEnabled()

    await user.click(
      screen.getByRole('button', { name: 'Delete 502 selected' })
    )
    await user.click(await screen.findByRole('button', { name: 'Delete' }))

    // Partial progress alert appears; 500 deleted (ids 2..501), 3 remain (kept id=1 + failed ids=502,503).
    // Crucially, kept id=1 MUST remain UNCHECKED, so only 2 items remain selected!
    expect(
      await screen.findByText(
        'Deleted 500 model(s) before an error occurred: Chunk 2 transient error'
      )
    ).toBeVisible()
    expect(
      await screen.findByRole('button', { name: 'Delete 2 selected' })
    ).toBeEnabled()
    expect(
      screen.getByRole('checkbox', { name: 'Select chunk-model-1' })
    ).not.toBeChecked()
    expect(onOpenChange).not.toHaveBeenCalled()

    // Retry submits ONLY the 2 failed IDs (502, 503) and NEVER deletes kept id=1!
    await user.click(screen.getByRole('button', { name: 'Delete 2 selected' }))
    await user.click(await screen.findByRole('button', { name: 'Delete' }))
    await waitFor(() => expect(post).toHaveBeenCalledTimes(3))
    expect(post).toHaveBeenNthCalledWith(3, '/api/models/delete', {
      model_ids: [502, 503],
      remove_from_channels: false,
      remove_pricing: false,
      only_unused: true,
    })
    expect(remaining.map((m) => m.id)).toEqual([1])
    expect(onOpenChange).toHaveBeenCalledWith(false)

    // Reopening clears stale error state
    rerender(
      <QueryClientProvider client={client}>
        <UnusedModelsCleanupDialog open={false} onOpenChange={onOpenChange} />
      </QueryClientProvider>
    )
    rerender(
      <QueryClientProvider client={client}>
        <UnusedModelsCleanupDialog open onOpenChange={onOpenChange} />
      </QueryClientProvider>
    )
    await waitFor(() =>
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    )
    client.clear()
  })
})
