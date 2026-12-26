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
import { createFileRoute, redirect } from '@tanstack/react-router'
import z from 'zod'

import { Channels } from '@/features/channels'
import { hasPermission } from '@/lib/admin-permissions'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

const channelsSearchSchema = z.object({
  view: z.enum(['provider', 'model-routing']).optional().catch('provider'),
  vendor: z.string().optional().catch(''),
  singlePointOnly: z.boolean().optional().catch(false),
  disabledOnly: z.boolean().optional().catch(false),
  page: z.number().optional().catch(1),
  pageSize: z
    .number()
    .transform((value) => Math.min(100, Math.max(1, Math.trunc(value))))
    .optional()
    .catch(undefined),
  status: z.array(z.string()).optional().catch([]),
  type: z.array(z.string()).optional().catch([]),
  group: z.array(z.string()).optional().catch([]),
  model: z.string().optional().catch(''),
})

export const Route = createFileRoute('/_authenticated/channels/')({
  beforeLoad: () => {
    const { auth } = useAuthStore.getState()

    if (
      !auth.user ||
      auth.user.role < ROLE.ADMIN ||
      !hasPermission(auth.user, 'channel', 'read')
    ) {
      throw redirect({
        to: '/403',
      })
    }
  },
  validateSearch: channelsSearchSchema,
  component: Channels,
})
