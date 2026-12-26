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

import { resolveChatUrl } from '../chat-links'

describe('resolveChatUrl', () => {
  it('encodes UTF-8 payloads for base64 deep links without throwing', () => {
    const resolved = resolveChatUrl({
      template: 'cherrystudio://providers/api-keys?v=1&data={cherryConfig}',
      apiKey: '测试-key',
      serverAddress: 'https://网关.example.com',
    })
    expect(resolved).toMatch(
      /^cherrystudio:\/\/providers\/api-keys\?v=1&data=.+/
    )
  })

  it('blocks javascript, data, vbscript, and file templates', () => {
    for (const template of [
      'javascript:alert(1)//{key}',
      'java\tscript:alert(1)//{key}',
      '\u0001javascript:alert(1)',
      'java\nscript:alert(1)',
      'da\tta:text/html,<script>alert(1)</script>',
      'DATA:text/html,<script>alert(1)</script>',
      'vb\rscript:msgbox(1)',
      'fi\tle:///etc/passwd',
    ]) {
      expect(
        resolveChatUrl({
          template,
          apiKey: 'sk-test',
          serverAddress: 'https://api.example.com',
        })
      ).toBe('')
    }
  })

  it('keeps LFMaas default brand in aqbotConfig links', () => {
    const resolved = resolveChatUrl({
      template: 'aqbot://import?{aqbotConfig}',
      apiKey: 'test',
      serverAddress: 'https://api.example.com',
    })
    expect(resolved).toContain('name=LFMaas')
    expect(resolved).toContain('apikey=sk-test')
  })
})
