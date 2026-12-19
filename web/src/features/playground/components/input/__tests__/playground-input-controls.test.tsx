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
import { render, screen } from '@testing-library/react'
import i18next from 'i18next'
import { beforeAll, describe, expect, test } from 'vitest'

import { PromptInput } from '@/components/ai-elements/prompt-input'
import { TooltipProvider } from '@/components/ui/tooltip'

import { PlaygroundInputControls } from '../playground-input-controls'

beforeAll(async () => {
  if (!i18next.isInitialized) {
    await i18next.init({ lng: 'en', resources: {} })
  }
})

describe('PlaygroundInputControls chat capability guard', () => {
  test('shows the No chat badge and disables Send when the selected model lacks chat support', () => {
    render(
      <TooltipProvider>
        <PromptInput onSubmit={() => undefined}>
          <PlaygroundInputControls
            groups={[{ label: 'video', value: 'video', ratio: 1 }]}
            groupValue='video'
            isChatUnsupported
            models={[
              {
                label: 'MiniMax-Hailuo-2.3 (No chat)',
                value: 'MiniMax-Hailuo-2.3',
              },
            ]}
            modelValue='MiniMax-Hailuo-2.3'
            onGroupChange={() => undefined}
            onModelChange={() => undefined}
            text='hello'
            tools={null}
          />
        </PromptInput>
      </TooltipProvider>
    )

    expect(screen.getAllByText('No chat').length).toBeGreaterThan(0)
    const sendButtons = screen.getAllByRole('button', { name: /Send/i })
    expect(sendButtons.length).toBeGreaterThan(0)
    for (const button of sendButtons) {
      expect(button).toBeDisabled()
    }
  })

  test('hides the warning badge and enables Send when chat is supported', () => {
    render(
      <TooltipProvider>
        <PromptInput onSubmit={() => undefined}>
          <PlaygroundInputControls
            groups={[{ label: 'chat', value: 'chat', ratio: 1 }]}
            groupValue='chat'
            isChatUnsupported={false}
            models={[{ label: 'gpt-4o', value: 'gpt-4o' }]}
            modelValue='gpt-4o'
            onGroupChange={() => undefined}
            onModelChange={() => undefined}
            text='hello'
            tools={null}
          />
        </PromptInput>
      </TooltipProvider>
    )

    expect(screen.queryByText('No chat')).not.toBeInTheDocument()
    const sendButtons = screen.getAllByRole('button', { name: /Send/i })
    expect(sendButtons.length).toBeGreaterThan(0)
    for (const button of sendButtons) {
      expect(button).toBeEnabled()
    }
  })
})
