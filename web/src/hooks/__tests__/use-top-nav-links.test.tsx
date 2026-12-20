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

function renderNavLinks(headerNavModules?: object) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  client.setQueryData(['status'], {
    HeaderNavModules: headerNavModules ? JSON.stringify(headerNavModules) : '',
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
