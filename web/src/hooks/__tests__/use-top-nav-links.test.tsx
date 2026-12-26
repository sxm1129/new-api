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
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderHook } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, test } from 'vitest'

import { useAuthStore } from '@/stores/auth-store'

import { useTopNavLinks } from '../use-top-nav-links'

afterEach(() => {
  useAuthStore.getState().auth.reset()
})

function renderNavLinks(headerNavModules?: object, docsLink?: string) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  client.setQueryData(['status'], {
    HeaderNavModules: headerNavModules ? JSON.stringify(headerNavModules) : '',
    ...(docsLink !== undefined ? { docs_link: docsLink } : {}),
  })
  function Wrapper(props: { children: ReactNode }) {
    return (
      <QueryClientProvider client={client}>
        {props.children}
      </QueryClientProvider>
    )
  }
  return renderHook(() => useTopNavLinks(), { wrapper: Wrapper }).result.current
}

describe('useTopNavLinks about visibility', () => {
  test('hides About by default when unset or false', () => {
    expect(renderNavLinks().some((link) => link.href === '/about')).toBe(false)
    expect(
      renderNavLinks({ home: true, docs: true }).some(
        (link) => link.href === '/about'
      )
    ).toBe(false)
    expect(
      renderNavLinks({ about: false }).some((link) => link.href === '/about')
    ).toBe(false)
  })

  test('shows About when explicitly enabled in HeaderNavModules', () => {
    const aboutLink = renderNavLinks({ about: true }).find(
      (link) => link.href === '/about'
    )
    expect(aboutLink).toMatchObject({ href: '/about' })
  })
})

describe('useTopNavLinks docs visibility', () => {
  test('omits Docs link when docs_link is unset or blank to avoid dead /docs 404', () => {
    expect(renderNavLinks({ docs: true }).some((l) => l.href === '/docs')).toBe(
      false
    )
    expect(
      renderNavLinks({ docs: true }, '   ').some((l) => l.title === 'Docs')
    ).toBe(false)
  })

  test('emits external Docs link when docs_link is configured', () => {
    const docs = renderNavLinks({ docs: true }, 'https://docs.example.com').find(
      (l) => l.href === 'https://docs.example.com'
    )
    expect(docs).toMatchObject({
      href: 'https://docs.example.com',
      external: true,
    })
  })
})
