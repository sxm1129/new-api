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
import { useQuery } from '@tanstack/react-query'
import { ChevronDown, History, X } from 'lucide-react'
import * as React from 'react'
import { useTranslation } from 'react-i18next'

import {
  StaticDataTable,
  type StaticDataTableColumn,
} from '@/components/data-table'
import { EmptyState } from '@/components/empty-state'
import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { StatusBadge } from '@/components/status-badge'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/ui/collapsible'
import { TitledCard } from '@/components/ui/titled-card'
import { maasQueryKeys } from '@/features/maas-tenant/query-keys'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'

import {
  listAdminBindingVerifications,
  parseVerificationEvidenceRef,
  type AdminCapabilityVerification,
  type AdminEndpointBinding,
} from './api'
import { TablePagination } from './edit-dialogs'
import {
  getEvidenceKindLabel,
  getVerificationResultLabel,
  MAAS_ADMIN_PAGE_SIZE,
} from './helpers'

export interface BindingVerificationsPanelProps {
  binding: AdminEndpointBinding
  onClose: () => void
}

interface VerificationEvidenceCellProps {
  evidenceRef?: string
  locale: string | undefined
}

function VerificationEvidenceCell(props: VerificationEvidenceCellProps) {
  const { t } = useTranslation()

  if (!props.evidenceRef) {
    return <span className='text-muted-foreground font-mono text-xs'>—</span>
  }

  const parsed = parseVerificationEvidenceRef(props.evidenceRef)
  if (!parsed) {
    return (
      <span className='text-muted-foreground font-mono text-xs break-all'>
        {props.evidenceRef}
      </span>
    )
  }

  const detailsObj = parsed.payload ?? parsed.raw

  return (
    <div
      className='flex flex-col gap-1'
      data-testid='maas-verification-evidence-parsed'
    >
      <div className='flex flex-wrap items-center gap-1.5'>
        {parsed.summary && (
          <span className='text-foreground text-xs'>{parsed.summary}</span>
        )}
        {parsed.latency_ms !== undefined && parsed.latency_ms >= 0 && (
          <Badge variant='outline' className='font-mono text-[11px]'>
            {t('{{ms}} ms', {
              ms: formatNumber(parsed.latency_ms, props.locale),
            })}
          </Badge>
        )}
      </div>
      <Collapsible>
        <CollapsibleTrigger className='text-muted-foreground hover:text-foreground inline-flex cursor-pointer items-center gap-1 text-xs underline-offset-2 hover:underline'>
          <ChevronDown className='size-3.5' aria-hidden='true' />
          <span>{t('Details')}</span>
        </CollapsibleTrigger>
        <CollapsibleContent>
          <pre className='bg-muted/50 mt-1 max-h-48 overflow-auto rounded-md border p-2 font-mono text-[11px] break-all whitespace-pre-wrap'>
            {JSON.stringify(detailsObj, null, 2)}
          </pre>
        </CollapsibleContent>
      </Collapsible>
    </div>
  )
}

export function BindingVerificationsPanel(
  props: BindingVerificationsPanelProps
) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const [verificationsPage, setVerificationsPage] = React.useState(1)

  React.useEffect(() => {
    setVerificationsPage(1)
  }, [props.binding.public_id])

  const verificationsQuery = useQuery({
    queryKey: [
      ...maasQueryKeys.adminBindingVerifications(props.binding.public_id),
      { page: verificationsPage, size: MAAS_ADMIN_PAGE_SIZE },
    ] as const,
    queryFn: ({ signal }) =>
      listAdminBindingVerifications(
        props.binding.public_id,
        { page: verificationsPage, size: MAAS_ADMIN_PAGE_SIZE },
        signal
      ),
  })

  const columns = React.useMemo<
    StaticDataTableColumn<AdminCapabilityVerification>[]
  >(
    () => [
      {
        id: 'operation_scenario',
        header: t('Operation Scenario'),
        cell: (row) => (
          <Badge variant='secondary'>{`${row.operation}:${row.scenario}`}</Badge>
        ),
      },
      {
        id: 'evidence_kind',
        header: t('Verification Method'),
        cell: (row) => (
          <Badge variant='outline'>
            {getEvidenceKindLabel(t, row.evidence_kind)}
          </Badge>
        ),
      },
      {
        id: 'result',
        header: t('Verification Result'),
        cell: (row) => (
          <StatusBadge
            label={getVerificationResultLabel(t, row.result)}
            variant={row.result === 'passed' ? 'success' : 'danger'}
            copyable={false}
          />
        ),
      },
      {
        id: 'evidence_ref',
        header: t('Evidence Reference'),
        cell: (row) => (
          <VerificationEvidenceCell
            evidenceRef={row.evidence_ref}
            locale={locale}
          />
        ),
      },
      {
        id: 'verified_at',
        header: t('Verified At'),
        cell: (row) => (
          <span className='text-muted-foreground text-xs'>
            {row.verified_at > 0
              ? new Date(row.verified_at * 1000).toLocaleString(locale)
              : '—'}
          </span>
        ),
      },
    ],
    [locale, t]
  )

  const renderContent = () => {
    if (verificationsQuery.isLoading) {
      return <LoadingState message={t('Loading verification history...')} />
    }
    if (verificationsQuery.isError) {
      return (
        <ErrorState
          title={t('Failed to load verification history')}
          onRetry={() => void verificationsQuery.refetch()}
        />
      )
    }
    return (
      <>
        <StaticDataTable
          columns={columns}
          data={verificationsQuery.data?.items ?? []}
          getRowKey={(row) => String(row.id)}
          emptyContent={
            <EmptyState
              className='min-h-[120px]'
              title={t('No verification records yet')}
            />
          }
        />
        <TablePagination
          page={verificationsPage}
          pageSize={verificationsQuery.data?.size || MAAS_ADMIN_PAGE_SIZE}
          total={verificationsQuery.data?.total ?? 0}
          onPageChange={setVerificationsPage}
          testId='maas-verifications-pagination'
        />
      </>
    )
  }

  return (
    <TitledCard
      title={t('Verification History')}
      description={t('Recorded verification evidence for {{model}}', {
        model: props.binding.upstream_model,
      })}
      icon={<History className='size-5' aria-hidden='true' />}
      action={
        <Button
          type='button'
          size='sm'
          variant='ghost'
          aria-label={t('Close verification history')}
          onClick={props.onClose}
        >
          <X className='size-4' aria-hidden='true' />
        </Button>
      }
    >
      <div data-testid='maas-binding-verifications-panel'>
        {renderContent()}
      </div>
    </TitledCard>
  )
}
