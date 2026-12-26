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
import { describe, expect, test } from 'vitest'

import { ERROR_MESSAGES } from '../../../constants'
import { parseRequestErrorDetails } from '../request-error-utils'

describe('parseRequestErrorDetails', () => {
  test('prefers OpenAI response.data.error.message and extracts error.code', () => {
    const details = parseRequestErrorDetails({
      message: 'Request failed with status code 400',
      response: {
        data: {
          error: {
            code: 'invalid_request_error',
            message: 'Model MiniMax-Hailuo-2.3 does not support chat',
          },
          message: 'Top-level fallback message',
        },
      },
    })

    expect(details).toEqual({
      errorCode: 'invalid_request_error',
      errorMessage: 'Model MiniMax-Hailuo-2.3 does not support chat',
    })
  })

  test('falls back to response.data.message when error.message is absent or empty', () => {
    const details = parseRequestErrorDetails({
      message: 'Request failed with status code 500',
      response: {
        data: {
          error: { code: 'server_error', message: '' },
          message: 'Backend unavailable',
        },
      },
    })

    expect(details).toEqual({
      errorCode: 'server_error',
      errorMessage: 'Backend unavailable',
    })
  })

  test('falls back to error.message when response data has no message', () => {
    expect(parseRequestErrorDetails({ message: 'Network Error' })).toEqual({
      errorCode: undefined,
      errorMessage: 'Network Error',
    })
  })

  test('falls back to default API error message when error object is empty', () => {
    expect(parseRequestErrorDetails(null)).toEqual({
      errorCode: undefined,
      errorMessage: ERROR_MESSAGES.API_REQUEST_ERROR,
    })
  })
})
