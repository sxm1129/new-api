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
  UpsertVolcAssetRequest,
  VolcAssetConfig,
  VolcAssetProviderFlavor,
  VolcAssetTestResponse,
} from '../types'

export interface VolcAssetDraft {
  base_url: string
  access_key_id: string
  secret_key: string
  project_name: string
  default_group: string
  provider_flavor: VolcAssetProviderFlavor
}

export interface VolcAssetFieldErrors {
  base_url?: string
  access_key_id?: string
  secret_key?: string
}

export const EMPTY_VOLC_ASSET_DRAFT: VolcAssetDraft = {
  base_url: '',
  access_key_id: '',
  secret_key: '',
  project_name: '',
  default_group: '',
  provider_flavor: '',
}

export function normalizeVolcAssetFlavor(
  value: unknown
): VolcAssetProviderFlavor {
  if (value === 'volcengine' || value === 'shanhai') {
    return value
  }
  return ''
}

export function normalizeVolcAssetConfig(
  data?: Partial<VolcAssetConfig> | null
): VolcAssetConfig {
  return {
    configured: data?.configured === true,
    base_url: typeof data?.base_url === 'string' ? data.base_url : '',
    access_key_id:
      typeof data?.access_key_id === 'string' ? data.access_key_id : '',
    has_secret_key: data?.has_secret_key === true,
    project_name:
      typeof data?.project_name === 'string' ? data.project_name : '',
    default_group:
      typeof data?.default_group === 'string' ? data.default_group : '',
    provider_flavor: normalizeVolcAssetFlavor(data?.provider_flavor),
    updated_time:
      typeof data?.updated_time === 'number' &&
      Number.isFinite(data.updated_time) &&
      data.updated_time > 0
        ? data.updated_time
        : 0,
  }
}

export function volcAssetConfigToDraft(
  config: VolcAssetConfig
): VolcAssetDraft {
  return {
    base_url: config.base_url,
    access_key_id: config.access_key_id,
    // Never pre-populate a secret key or masked placeholder.
    secret_key: '',
    project_name: config.project_name,
    default_group: config.default_group,
    provider_flavor: config.provider_flavor,
  }
}

export function isVolcAssetDraftDirty(
  draft: VolcAssetDraft,
  baseline: VolcAssetDraft
): boolean {
  return (
    draft.base_url !== baseline.base_url ||
    draft.access_key_id !== baseline.access_key_id ||
    draft.secret_key !== baseline.secret_key ||
    draft.project_name !== baseline.project_name ||
    draft.default_group !== baseline.default_group ||
    draft.provider_flavor !== baseline.provider_flavor
  )
}

export function requiresVolcAssetSecretReentry(
  draft: VolcAssetDraft,
  config?: VolcAssetConfig | null
): boolean {
  if (!config?.configured || !config.has_secret_key) {
    return false
  }
  return (
    draft.base_url.trim() !== config.base_url ||
    draft.access_key_id.trim() !== config.access_key_id
  )
}

export function isValidVolcAssetBaseUrl(value: string): boolean {
  const trimmed = value.trim()
  if (!trimmed) return false
  if (/[?#]/.test(trimmed)) return false
  try {
    const parsed = new URL(trimmed)
    return (
      parsed.protocol === 'https:' &&
      Boolean(parsed.hostname) &&
      !parsed.username &&
      !parsed.password &&
      !parsed.search &&
      !parsed.hash
    )
  } catch {
    return false
  }
}

export function validateVolcAssetDraft(
  draft: VolcAssetDraft,
  hasSavedSecretKey: boolean,
  requiresSecretOnChange = false
): VolcAssetFieldErrors {
  const errors: VolcAssetFieldErrors = {}
  const baseUrl = draft.base_url.trim()
  if (!baseUrl) {
    errors.base_url = 'Base URL is required'
  } else if (!isValidVolcAssetBaseUrl(baseUrl)) {
    errors.base_url =
      'Base URL must be a valid HTTPS URL without credentials, query, or fragment'
  }

  if (!draft.access_key_id.trim()) {
    errors.access_key_id = 'Access Key ID is required'
  }

  if (!draft.secret_key.trim()) {
    if (!hasSavedSecretKey) {
      errors.secret_key = 'Secret Key is required'
    } else if (requiresSecretOnChange) {
      errors.secret_key =
        'Secret Key must be re-entered when changing Asset Base URL or Access Key ID'
    }
  }

  return errors
}

export function buildVolcAssetPayload(
  draft: VolcAssetDraft
): UpsertVolcAssetRequest {
  const payload: UpsertVolcAssetRequest = {
    base_url: draft.base_url.trim(),
    access_key_id: draft.access_key_id.trim(),
    project_name: draft.project_name.trim(),
    default_group: draft.default_group.trim(),
    provider_flavor: normalizeVolcAssetFlavor(draft.provider_flavor),
  }

  const trimmedSecretKey = draft.secret_key.trim()
  if (trimmedSecretKey) {
    payload.secret_key = trimmedSecretKey
  }

  return payload
}

export function extractVolcAssetTestLatencyMs(
  response: VolcAssetTestResponse
): number | undefined {
  const latencyMs = response.data?.latency_ms
  if (
    typeof latencyMs === 'number' &&
    Number.isFinite(latencyMs) &&
    latencyMs >= 0
  ) {
    return Math.round(latencyMs)
  }

  if (
    typeof response.time === 'number' &&
    Number.isFinite(response.time) &&
    response.time > 0
  ) {
    return Math.round(response.time * 1000)
  }

  return undefined
}
