/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.
*/
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, test, vi } from 'vitest'

import { HeroTerminalDemo } from '../components/hero-terminal-demo'
import { RoutingVisualizer } from '../components/routing-visualizer'
import { Hero } from '../components/sections/hero'

describe('Hero & Routing Visualizer Components', () => {
  test('RoutingVisualizer component is defined', () => {
    expect(RoutingVisualizer).toBeDefined()
    expect(typeof RoutingVisualizer).toBe('function')
  })

  test('Hero section component is defined', () => {
    expect(Hero).toBeDefined()
    expect(typeof Hero).toBe('function')
  })
})

test('selecting a protocol updates both response counters without submitting an enclosing form', async () => {
  const user = userEvent.setup()
  const submit = vi.fn((event: React.FormEvent) => event.preventDefault())
  render(
    <form onSubmit={submit}>
      <HeroTerminalDemo />
    </form>
  )
  expect(screen.getByText('/v1/chat/completions')).toBeVisible()
  const claude = screen.getByRole('button', { name: 'Claude' })
  claude.focus()
  await user.keyboard('{Enter}')
  expect(submit).not.toHaveBeenCalled()
  expect(await screen.findByText('/v1/messages')).toBeVisible()
  expect(claude).toHaveAttribute('aria-pressed', 'true')
  expect(screen.getByText('"Claude message routed."')).toBeVisible()
  expect(screen.getByText('11')).toBeVisible()
  expect(screen.getByText('18')).toBeVisible()
})
