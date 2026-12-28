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
import { describe, expect, it } from 'vitest'

import { parseStrictPositiveSafeInt } from '../helpers'

describe('parseStrictPositiveSafeInt', () => {
  it('parses strictly positive safe integers', () => {
    expect(parseStrictPositiveSafeInt('1')).toBe(1)
    expect(parseStrictPositiveSafeInt('500000')).toBe(500000)
    expect(parseStrictPositiveSafeInt('  1001  ')).toBe(1001)
    expect(parseStrictPositiveSafeInt(String(Number.MAX_SAFE_INTEGER))).toBe(
      Number.MAX_SAFE_INTEGER
    )
  })

  it('rejects comma-grouped, decimal, scientific, negative, zero, and unsafe values', () => {
    expect(parseStrictPositiveSafeInt('')).toBeNull()
    expect(parseStrictPositiveSafeInt('0')).toBeNull()
    expect(parseStrictPositiveSafeInt('-100')).toBeNull()
    expect(parseStrictPositiveSafeInt('500,000')).toBeNull()
    expect(parseStrictPositiveSafeInt('500.5')).toBeNull()
    expect(parseStrictPositiveSafeInt('1e6')).toBeNull()
    expect(parseStrictPositiveSafeInt('100abc')).toBeNull()
    expect(parseStrictPositiveSafeInt('9007199254740992')).toBeNull()
    expect(parseStrictPositiveSafeInt('9007199254740993')).toBeNull()
  })
})
