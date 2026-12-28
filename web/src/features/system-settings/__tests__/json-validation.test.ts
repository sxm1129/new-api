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

import { getJsonError } from '../integrations/utils'
import { validateJsonString } from '../models/utils'

describe('settings JSON validation', () => {
  it.each([
    ['LF', '\n', 13],
    ['CRLF', '\r\n', 15],
    ['CR', '\r', 13],
  ] as const)(
    'locates a missing comma in %s input in both editors',
    (_, newline, position) => {
      const value = ['{', '  "a": 1', '  "b": 2', '}'].join(newline)
      const result = validateJsonString(value)

      expect(result.valid).toBe(false)
      expect(result.error).toEqual({
        type: 'syntax',
        line: 3,
        column: 3,
        position,
        missingCommaLine: 2,
      })
      expect(result.message).toContain('Error at line 3, column 3')
      expect(result.message).toContain('check line 2 for missing comma')
      expect(getJsonError(value)).toBe(result.message)
    }
  )

  it('distinguishes required and structural errors from syntax errors', () => {
    expect(validateJsonString(' ', { allowEmpty: false })).toEqual({
      valid: false,
      message: 'Value is required',
      error: { type: 'required' },
    })
    expect(validateJsonString('{}', { predicate: Array.isArray })).toEqual({
      valid: false,
      message: 'JSON structure is invalid',
      error: { type: 'structure' },
    })
    expect(getJsonError('{}', Array.isArray)).toBe('JSON structure is invalid')
    expect(getJsonError('[]', Array.isArray)).toBeNull()
  })
})
