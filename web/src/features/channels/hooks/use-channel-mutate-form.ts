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
import { useMutation } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import {
  ADMIN_PERMISSION_ACTIONS,
  ADMIN_PERMISSION_RESOURCES,
  hasPermission,
} from '@/lib/admin-permissions'
import { handleServerError } from '@/lib/handle-server-error'
import {
  createServerError,
  requireServerSuccess,
} from '@/lib/server-error-message'
import { useAuthStore } from '@/stores/auth-store'

import { createChannel, getChannel, updateChannel } from '../api'
import { ERROR_MESSAGES, SUCCESS_MESSAGES } from '../constants'
import {
  selectChannelUpdateFields,
  warnUnpricedChannelModels,
  transformChannelToFormDefaults,
  transformFormDataToCreatePayload,
  transformFormDataToUpdatePayload,
  type ChannelFieldBaseline,
  type ChannelFormValues,
  type ChannelSnapshotField,
} from '../lib'
import type { Channel } from '../types'

type UseChannelMutateFormParams = {
  currentRow?: Channel | null
  isEditing: boolean
  isMultiKeyChannel: boolean
  routingDefaults?: Pick<ChannelFormValues, 'weight' | 'priority'>
  openedChannelEdit?: () => {
    form: ChannelFormValues
    baseline: ChannelFieldBaseline
  } | null
  onSuccess: () => void
}

const SENSITIVE_SNAPSHOT_FIELDS = [
  'base_url',
  'param_override',
  'settings',
  'setting',
  'type',
  'header_override',
  'openai_organization',
] as const satisfies readonly ChannelSnapshotField[]

const SENSITIVE_UPDATE_FIELDS = [
  'type',
  'key',
  'base_url',
  'openai_organization',
  'param_override',
  'header_override',
  'setting',
  'settings',
  'other',
] satisfies (keyof Channel)[]

export function useChannelMutateForm(props: UseChannelMutateFormParams) {
  const { t } = useTranslation()
  const currentUser = useAuthStore((s) => s.auth.user)
  const canEditSensitive = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.CHANNEL,
    ADMIN_PERMISSION_ACTIONS.SENSITIVE_WRITE
  )

  return useMutation({
    mutationFn: async (
      data: ChannelFormValues
    ): Promise<{
      messageKey: string
      channelId?: number
      saveResponse: { unpriced_models?: string[] }
    }> => {
      if (props.isEditing && props.currentRow) {
        const opened = props.openedChannelEdit?.()
        if (!opened) {
          throw createServerError(
            { success: false },
            t(ERROR_MESSAGES.UPDATE_FAILED)
          )
        }
        const latest = requireServerSuccess(
          await getChannel(props.currentRow.id)
        )
        if (!latest.data) {
          throw createServerError(latest, t(ERROR_MESSAGES.UPDATE_FAILED))
        }
        const payload = selectChannelUpdateFields(
          transformFormDataToUpdatePayload(data, props.currentRow.id),
          opened.form,
          transformChannelToFormDefaults(latest.data),
          opened.baseline,
          props.currentRow.id
        )
        // A separate editor may have saved new routing values since the
        // drawer opened. Preserve explicit edits, including a new zero.
        for (const field of ['weight', 'priority'] as const) {
          if (data[field] === props.routingDefaults?.[field]) {
            delete payload[field]
          }
        }
        if (!data.key?.trim()) {
          delete payload.key
        }
        if (!canEditSensitive) {
          for (const field of SENSITIVE_UPDATE_FIELDS) {
            delete payload[field]
          }
          if (payload.expected) {
            for (const field of SENSITIVE_SNAPSHOT_FIELDS) {
              delete payload.expected[field]
            }
            if (Object.keys(payload.expected).length === 0) {
              delete payload.expected
            }
          }
        }
        const payloadWithKeyMode =
          canEditSensitive &&
          props.isMultiKeyChannel &&
          data.key?.trim() &&
          data.key_mode
            ? {
                ...payload,
                key_mode: data.key_mode,
              }
            : payload

        const response = await updateChannel(props.currentRow.id, {
          ...payloadWithKeyMode,
          ...(canEditSensitive &&
          props.isMultiKeyChannel &&
          data.multi_key_type !== opened.form.multi_key_type
            ? { multi_key_mode: data.multi_key_type }
            : {}),
        })
        if (!response.success) {
          throw createServerError(response, t(ERROR_MESSAGES.UPDATE_FAILED))
        }
        return {
          messageKey: SUCCESS_MESSAGES.UPDATED,
          saveResponse: response,
        }
      }

      const payload = transformFormDataToCreatePayload(data)
      const response = await createChannel(payload)
      if (!response.success) {
        throw createServerError(response, t(ERROR_MESSAGES.CREATE_FAILED))
      }
      // A login plugin opens its login dialog on the new channel.
      return {
        messageKey: SUCCESS_MESSAGES.CREATED,
        channelId: response.data?.ids?.[0],
        saveResponse: response,
      }
    },
    onSuccess: (result) => {
      toast.success(t(result.messageKey))
      warnUnpricedChannelModels(result.saveResponse, t)
      props.onSuccess()
    },
    onError: (error: unknown) => {
      handleServerError(error, t(ERROR_MESSAGES.CREATE_FAILED))
    },
  })
}
