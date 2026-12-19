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
import type {
  GroupOption,
  ModelOption,
  PlaygroundModelCapability,
} from '../../types'

const CHAT_OPERATION = 'chat'

export function isModelChatUnsupported(
  modelName: string,
  capabilities?: PlaygroundModelCapability[]
): boolean {
  if (!modelName || !capabilities || capabilities.length === 0) {
    return false
  }

  const exact = capabilities.find((cap) => cap?.model === modelName)
  if (exact) {
    return (
      Array.isArray(exact.operations) &&
      exact.operations.length > 0 &&
      !exact.operations.includes(CHAT_OPERATION)
    )
  }

  const lowerName = modelName.toLowerCase()
  const folded = capabilities.filter(
    (cap) =>
      typeof cap?.model === 'string' &&
      cap.model.toLowerCase() === lowerName &&
      Array.isArray(cap.operations)
  )
  if (folded.length === 0) {
    return false
  }

  return folded.every(
    (cap) =>
      cap.operations.length > 0 && !cap.operations.includes(CHAT_OPERATION)
  )
}

export function getModelFallback(
  models: ModelOption[],
  currentModel: string,
  capabilities?: PlaygroundModelCapability[]
): string | null {
  const hasCurrentModel = models.some((model) => model.value === currentModel)

  if (hasCurrentModel || models.length === 0) {
    return null
  }

  return (
    models.find((model) => !isModelChatUnsupported(model.value, capabilities))
      ?.value ?? models[0].value
  )
}

export function shouldClearModelForGroup(
  models: ModelOption[],
  currentModel: string
): boolean {
  if (currentModel === '') {
    return false
  }

  return !models.some((model) => model.value === currentModel)
}

export function getGroupFallback(
  groups: GroupOption[],
  currentGroup: string
): string | null {
  const hasCurrentGroup = groups.some((group) => group.value === currentGroup)

  if (hasCurrentGroup || groups.length === 0) {
    return null
  }

  return (
    groups.find((group) => group.value === 'default')?.value ?? groups[0].value
  )
}

export function getOptionLoadErrorMessage(
  error: unknown,
  fallbackMessage: string
): string {
  return error instanceof Error ? error.message : fallbackMessage
}
