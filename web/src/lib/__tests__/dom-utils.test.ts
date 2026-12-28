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
import { afterEach, describe, expect, it, vi } from 'vitest'

import {
  getSafeExternalHttpUrl,
  openExternalUrlWithStatus,
  openSafeExternalUrl,
} from '../dom-utils'

afterEach(() => {
  vi.restoreAllMocks()
})

describe('safe external URL helpers', () => {
  it('accepts http and https URLs and rejects unsafe schemes', () => {
    expect(getSafeExternalHttpUrl('https://example.com/pay?a=1')).toBe(
      'https://example.com/pay?a=1'
    )
    expect(getSafeExternalHttpUrl(' http://localhost:3000/ok ')).toBe(
      'http://localhost:3000/ok'
    )
    expect(getSafeExternalHttpUrl('javascript:alert(1)')).toBeNull()
    expect(getSafeExternalHttpUrl('data:text/html,<h1>x</h1>')).toBeNull()
    expect(getSafeExternalHttpUrl('file:///etc/passwd')).toBeNull()
    expect(getSafeExternalHttpUrl('not a url')).toBeNull()
  })

  it('opens safe URLs with noopener,noreferrer and refuses unsafe ones', () => {
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null)

    expect(openSafeExternalUrl('javascript:alert(1)')).toBe(false)
    expect(openSpy).not.toHaveBeenCalled()

    expect(openSafeExternalUrl('https://example.com/doc')).toBe(true)
    expect(openSpy).toHaveBeenCalledWith(
      'https://example.com/doc',
      '_blank',
      'noopener,noreferrer'
    )
  })

  it('distinguishes blocked popups from opened windows and clears opener', () => {
    const fakePopup = { opener: window } as unknown as Window
    const openSpy = vi
      .spyOn(window, 'open')
      .mockReturnValueOnce(fakePopup)
      .mockReturnValueOnce(null)

    expect(openExternalUrlWithStatus('javascript:void(0)')).toBe('invalid')
    expect(openExternalUrlWithStatus('https://stripe.example/checkout')).toBe(
      'opened'
    )
    expect(fakePopup.opener).toBeNull()
    expect(openExternalUrlWithStatus('https://stripe.example/checkout')).toBe(
      'blocked'
    )
    expect(openSpy).toHaveBeenCalledTimes(2)
    expect(openSpy).toHaveBeenCalledWith(
      'https://stripe.example/checkout',
      '_blank'
    )
  })
})
