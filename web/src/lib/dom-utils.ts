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
export function getSafeExternalHttpUrl(rawUrl: string): string | null {
  const trimmed = rawUrl.trim()
  if (!trimmed) return null
  try {
    const parsed = new URL(trimmed)
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
      return null
    }
    return parsed.href
  } catch {
    return null
  }
}

export function openSafeExternalUrl(rawUrl: string): boolean {
  const safeUrl = getSafeExternalHttpUrl(rawUrl)
  if (!safeUrl || typeof window === 'undefined') return false
  window.open(safeUrl, '_blank', 'noopener,noreferrer')
  return true
}

/**
 * Opens a trusted http(s) URL in a new tab while detecting popup blockers.
 * We intentionally omit the `noopener` window feature (which forces browsers
 * to return `null` even on success) and clear `popup.opener = null` immediately.
 */
export function openExternalUrlWithStatus(
  rawUrl: string
): 'opened' | 'blocked' | 'invalid' {
  const safeUrl = getSafeExternalHttpUrl(rawUrl)
  if (!safeUrl || typeof window === 'undefined') return 'invalid'
  const popup = window.open(safeUrl, '_blank')
  if (!popup) return 'blocked'
  try {
    popup.opener = null
  } catch {
    // Ignore cross-origin opener assignment errors.
  }
  return 'opened'
}

export function applyFaviconToDom(url: string) {
  if (typeof document === 'undefined' || !url) return
  try {
    const next = new URL(url, window.location.href).href
    const existing =
      document.querySelectorAll<HTMLLinkElement>('link[rel~="icon"]')
    if (existing.length === 1 && existing[0].href === next) return
    const link = document.createElement('link')
    link.rel = 'icon'
    link.href = url
    existing.forEach((l) => l.remove())
    document.head.appendChild(link)
  } catch {
    // Ignore malformed URLs
  }
}
