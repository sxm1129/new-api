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

import type { QueryClient } from '@tanstack/react-query'

import { hasPermission } from '@/lib/admin-permissions'
import { useAuthStore } from '@/stores/auth-store'

export const CHANNEL_FIELD_UPDATE_DELAY_MS = 800

interface ChannelFieldUpdateTimers {
  setTimeout: (callback: () => void, delay: number) => number
  clearTimeout: (id: number) => void
}

const browserTimers: ChannelFieldUpdateTimers = {
  setTimeout: (callback, delay) => window.setTimeout(callback, delay),
  clearTimeout: (id) => window.clearTimeout(id),
}

export function createChannelFieldUpdateScheduler(
  onUpdate: (value: number) => void,
  timers: ChannelFieldUpdateTimers = browserTimers
) {
  let timeoutId: number | undefined
  let pendingValue: number | undefined

  const clearPendingTimer = () => {
    if (timeoutId === undefined) return
    timers.clearTimeout(timeoutId)
    timeoutId = undefined
  }

  const commitPendingValue = () => {
    clearPendingTimer()
    if (pendingValue === undefined) return

    const value = pendingValue
    pendingValue = undefined
    onUpdate(value)
  }

  return {
    schedule(value: number) {
      clearPendingTimer()
      pendingValue = value
      timeoutId = timers.setTimeout(
        commitPendingValue,
        CHANNEL_FIELD_UPDATE_DELAY_MS
      )
    },
    flush: commitPendingValue,
    cancel() {
      clearPendingTimer()
      pendingValue = undefined
    },
  }
}

type FieldSave = () => Promise<boolean>
type FieldWrites = Map<string, Promise<boolean>>

const pendingWrites = new WeakMap<QueryClient, FieldWrites>()

export function discardChannelFieldWrites(client: QueryClient) {
  pendingWrites.delete(client)
}

// Only committed writes join the queue. A remounted row shares the same
// queue until its session changes or the channel permission is revoked.
export function channelFieldWriter(
  client: QueryClient,
  id: number,
  field: 'priority' | 'weight'
) {
  const { user, session } = useAuthStore.getState().auth
  const key = `${id}:${field}`

  const authorized = () => {
    const auth = useAuthStore.getState().auth
    return (
      auth.session?.sid === session?.sid &&
      auth.user?.id === user?.id &&
      hasPermission(auth.user, 'channel', 'write')
    )
  }

  return (save: FieldSave) => {
    if (!authorized()) return Promise.resolve(false)
    let writes = pendingWrites.get(client)
    if (!writes) {
      writes = new Map()
      pendingWrites.set(client, writes)
    }
    // Even a temporary loss of access invalidates an already queued edit.
    const unsubscribe = useAuthStore.subscribe(() => {
      if (pendingWrites.get(client) === writes && !authorized()) {
        discardChannelFieldWrites(client)
      }
    })
    const request = enqueueFieldWrite(writes, key, () => {
      if (writes !== pendingWrites.get(client)) return Promise.resolve(false)
      return save()
    })
    void request.then(unsubscribe)
    return request
  }
}

function enqueueFieldWrite(writes: FieldWrites, key: string, save: FieldSave) {
  const previous = writes.get(key)
  const request = (previous ? previous.then(save) : save()).catch(() => false)
  writes.set(key, request)
  void request.then(() => {
    if (writes.get(key) === request) writes.delete(key)
  })
  return request
}

export function createChannelFieldEditor(
  initial: number,
  save: (value: number) => Promise<boolean>,
  display: (value: number) => void,
  timers: ChannelFieldUpdateTimers = browserTimers,
  write = enqueueFieldWrite.bind(null, new Map(), 'field')
) {
  let confirmed = initial
  let revision = 0
  let pending: number | undefined
  let committed = 0
  const scheduler = createChannelFieldUpdateScheduler(commit, timers)

  async function commit(value: number) {
    const version = revision
    if (committed || value !== confirmed) {
      committed++
      const success = await write(() => save(value))
      committed--
      if (success) confirmed = value
    }
    if (version !== revision) return
    pending = undefined
    display(confirmed)
  }

  return {
    schedule(value: number) {
      if (pending === value) return
      pending = value
      revision++
      display(value)
      scheduler.schedule(value)
    },
    flush: scheduler.flush,
    sync(value: number) {
      // A preceding editor may have saved since this row mounted. Keep the
      // fresh rollback value without replacing the user's pending edit.
      confirmed = value
      if (pending === undefined) display(value)
    },
    cancel() {
      revision++
      pending = undefined
      scheduler.cancel()
    },
  }
}
