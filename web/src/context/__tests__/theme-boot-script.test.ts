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
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { THEME_STORAGE_KEYS } from '@/lib/theme-storage'

// The inline script in index.html must apply the theme class before React
// mounts; Dark Reader checks `html.dark` only once while the page loads.
const html = readFileSync(
  resolve(import.meta.dirname, '../../../index.html'),
  'utf8'
)
const head = new DOMParser().parseFromString(html, 'text/html').head
const classicTypes = new Set(['', 'text/javascript', 'application/javascript'])
const originalLocation = window.location.href
const originalState = window.history.state

function runBootScripts() {
  // Run the inline classic scripts in document order, including URL cleanup.
  for (const script of head.querySelectorAll('script')) {
    if (script.src || !classicTypes.has(script.type)) continue
    new Function(script.text)()
  }
}

function mockSystemDarkMode(dark: boolean) {
  vi.spyOn(window, 'matchMedia').mockImplementation(
    (query: string) =>
      ({
        matches: dark && query === '(prefers-color-scheme: dark)',
        media: query,
      }) as MediaQueryList
  )
}

beforeEach(() => {
  localStorage.clear()
})

afterEach(() => {
  vi.restoreAllMocks()
  window.history.replaceState(originalState, '', originalLocation)
  localStorage.clear()
  document.documentElement.classList.remove('light', 'dark')
})

describe('index.html theme boot script', () => {
  it('applies the saved theme while clearing free text from a legacy channel link', () => {
    window.history.replaceState(
      null,
      '',
      '/console/channel?filter=old&keyword=old&model=gpt#list'
    )
    mockSystemDarkMode(false)
    localStorage.setItem(THEME_STORAGE_KEYS.mode, 'dark')

    runBootScripts()

    expect(window.location.href).toBe(
      `${window.location.origin}/console/channel?model=gpt#list`
    )
    expect(document.documentElement).toHaveClass('dark')
  })

  it('removes repeated and mixed-case search keys before the channel page loads', () => {
    const state = { page: 2 }
    window.history.replaceState(
      state,
      '',
      '/channels/?%4Beyword=old&FILTER=x&group=vip&filter=y&FILTER=z#list'
    )
    mockSystemDarkMode(false)

    runBootScripts()

    expect(window.location.href).toBe(
      `${window.location.origin}/channels/?group=vip#list`
    )
    expect(window.history.state).toEqual(state)
  })

  it('applies the saved dark preference to html before React mounts', () => {
    mockSystemDarkMode(false)
    localStorage.setItem(THEME_STORAGE_KEYS.mode, 'dark')

    runBootScripts()

    expect(document.documentElement).toHaveClass('dark')
    expect(document.documentElement).not.toHaveClass('light')
  })

  it('applies the saved light preference even when the system is dark', () => {
    mockSystemDarkMode(true)
    localStorage.setItem(THEME_STORAGE_KEYS.mode, 'light')

    runBootScripts()

    expect(document.documentElement).toHaveClass('light')
    expect(document.documentElement).not.toHaveClass('dark')
  })

  it('follows the system dark mode when no preference is saved', () => {
    mockSystemDarkMode(true)

    runBootScripts()

    expect(document.documentElement).toHaveClass('dark')
  })

  it('follows the system light mode when the saved value is invalid', () => {
    mockSystemDarkMode(false)
    localStorage.setItem(THEME_STORAGE_KEYS.mode, 'sepia')

    runBootScripts()

    expect(document.documentElement).toHaveClass('light')
  })
})
