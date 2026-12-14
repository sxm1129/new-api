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
import { selectLatestRelease, type SystemRelease } from './releases'

// Private deployments must opt in at build time before contacting GitHub.
export function systemUpdateChecksEnabled(): boolean {
  return import.meta.env.PUBLIC_ENABLE_SYSTEM_UPDATE_CHECKS === 'true'
}

export type UpdateCheckErrorCode =
  | 'network'
  | 'rate-limit'
  | 'timeout'
  | 'payload'

export class UpdateCheckError extends Error {
  constructor(public readonly code: UpdateCheckErrorCode) {
    super(code)
    this.name = 'UpdateCheckError'
  }
}

export async function fetchLatestSystemRelease(
  signal?: AbortSignal
): Promise<SystemRelease | null> {
  if (!systemUpdateChecksEnabled()) return null
  signal?.throwIfAborted()
  const timeout = new AbortController()
  const requestSignal = signal
    ? AbortSignal.any([signal, timeout.signal])
    : timeout.signal
  const timer = setTimeout(() => timeout.abort(), 10_000)

  try {
    const response = await fetch(
      'https://api.github.com/repos/QuantumNous/new-api/releases?per_page=100',
      {
        credentials: 'omit',
        referrerPolicy: 'no-referrer',
        headers: { Accept: 'application/vnd.github+json' },
        signal: requestSignal,
      }
    )
    if (response.status === 403 || response.status === 429) {
      throw new UpdateCheckError('rate-limit')
    }
    if (!response.ok) throw new UpdateCheckError('network')

    const body = await response.text()
    try {
      return selectLatestRelease(JSON.parse(body))
    } catch {
      throw new UpdateCheckError('payload')
    }
  } catch (error) {
    if (signal?.aborted) throw error
    if (timeout.signal.aborted) throw new UpdateCheckError('timeout')
    if (error instanceof UpdateCheckError) throw error
    throw new UpdateCheckError('network')
  } finally {
    clearTimeout(timer)
  }
}
