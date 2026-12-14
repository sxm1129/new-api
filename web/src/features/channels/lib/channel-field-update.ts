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

// One editor per channel and field. Serialize writes so a slower request cannot
// overwrite a later value on the server. Only the newest edit controls display.
export function createChannelFieldEditor(
  initial: number,
  save: (value: number) => Promise<boolean>,
  display: (value: number) => void,
  timers: ChannelFieldUpdateTimers = browserTimers
) {
  let confirmed = initial
  let revision = 0
  let pending = false
  let inFlight: number | undefined
  let latest: number | undefined
  let queued: number | undefined
  const scheduler = createChannelFieldUpdateScheduler(commit, timers)

  async function commit(value: number) {
    if (inFlight !== undefined) {
      queued = value
      return
    }
    const version = revision
    if (value !== confirmed) {
      inFlight = value
      const success = await save(value).catch(() => false)
      inFlight = undefined
      if (success) confirmed = value
    }
    if (version === revision || (pending && latest === value)) {
      queued = undefined
      scheduler.cancel()
      pending = false
      display(confirmed)
    }
    if (queued !== undefined) {
      const next = queued
      queued = undefined
      void commit(next)
    }
  }

  return {
    schedule(value: number) {
      if (pending && latest === value) return
      latest = value
      revision++
      pending = true
      queued = undefined
      display(value)
      scheduler.schedule(value)
    },
    flush: scheduler.flush,
    sync(value: number) {
      if (!pending) {
        confirmed = value
        display(value)
      }
    },
    cancel() {
      revision++
      queued = undefined
      pending = false
      scheduler.cancel()
    },
  }
}
