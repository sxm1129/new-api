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
import { createFileRoute } from '@tanstack/react-router'
import * as React from 'react'
import { useTranslation } from 'react-i18next'

import { Main } from '@/components/layout'
import { LoadingState } from '@/components/loading-state'
import { Label } from '@/components/ui/label'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'
import { MaaSCatalogWorkspace } from '@/features/maas-catalog'
import { useMaaSTenant } from '@/features/maas-tenant/context'

const PUBLIC_CATALOG_VALUE = '__public__'

function MaaSCatalogRoute() {
  const { t } = useTranslation()
  const tenant = useMaaSTenant()
  const [isPublicMode, setIsPublicMode] = React.useState(false)

  const isResolvingScope =
    !isPublicMode &&
    !tenant.error &&
    (tenant.isLoadingOrganizations ||
      tenant.isLoadingProjects ||
      tenant.isLoadingContext ||
      (tenant.organizations.length > 0 && tenant.organizationId === null) ||
      (tenant.organizationId !== null && !tenant.organization) ||
      (tenant.projects.length > 0 && tenant.projectId === null) ||
      (tenant.projectId !== null && !tenant.project))

  const scope = React.useMemo(
    () =>
      isPublicMode
        ? {}
        : {
            organization_id: tenant.organization?.public_id,
            project_id: tenant.project?.public_id,
          },
    [isPublicMode, tenant.organization?.public_id, tenant.project?.public_id]
  )

  const organizationOptions = React.useMemo(() => {
    const selectedOrg = tenant.organization
    if (
      selectedOrg &&
      !tenant.organizations.some(
        (org) => org.public_id === selectedOrg.public_id
      )
    ) {
      return [selectedOrg, ...tenant.organizations]
    }
    return tenant.organizations
  }, [tenant.organization, tenant.organizations])

  const projectOptions = React.useMemo(() => {
    const selectedProj = tenant.project
    if (
      selectedProj &&
      !tenant.projects.some((proj) => proj.public_id === selectedProj.public_id)
    ) {
      return [selectedProj, ...tenant.projects]
    }
    return tenant.projects
  }, [tenant.project, tenant.projects])

  const renderProjectOptions = () => {
    if (isPublicMode) {
      return (
        <NativeSelectOption value=''>{t('Public Catalog')}</NativeSelectOption>
      )
    }
    if (projectOptions.length === 0) {
      return (
        <NativeSelectOption value=''>
          {t('No projects available')}
        </NativeSelectOption>
      )
    }
    return projectOptions.map((proj) => (
      <NativeSelectOption key={proj.public_id} value={proj.public_id}>
        {proj.name}
      </NativeSelectOption>
    ))
  }

  return (
    <Main className='overflow-y-auto p-4 sm:p-6'>
      <div className='flex flex-col gap-6'>
        {!tenant.isLoadingOrganizations && (
          <div
            className='bg-card grid gap-4 rounded-xl border p-4 sm:grid-cols-2'
            data-testid='maas-catalog-scope-bar'
          >
            <div className='flex flex-col gap-1.5'>
              <Label htmlFor='maas-catalog-org-select'>
                {t('Catalog Scope')}
              </Label>
              <NativeSelect
                id='maas-catalog-org-select'
                aria-label={t('Catalog Scope')}
                className='w-full'
                value={
                  isPublicMode
                    ? PUBLIC_CATALOG_VALUE
                    : (tenant.organizationId ?? PUBLIC_CATALOG_VALUE)
                }
                onChange={(event) => {
                  const next = event.target.value
                  if (next === PUBLIC_CATALOG_VALUE) {
                    setIsPublicMode(true)
                    return
                  }
                  setIsPublicMode(false)
                  tenant.selectOrganization(next)
                }}
              >
                <NativeSelectOption value={PUBLIC_CATALOG_VALUE}>
                  {t('Public Catalog')}
                </NativeSelectOption>
                {organizationOptions.map((org) => (
                  <NativeSelectOption key={org.public_id} value={org.public_id}>
                    {org.name}
                  </NativeSelectOption>
                ))}
              </NativeSelect>
            </div>

            <div className='flex flex-col gap-1.5'>
              <Label htmlFor='maas-catalog-project-select'>
                {t('Project')}
              </Label>
              <NativeSelect
                id='maas-catalog-project-select'
                aria-label={t('Project')}
                className='w-full'
                value={isPublicMode ? '' : (tenant.projectId ?? '')}
                disabled={
                  isPublicMode ||
                  !tenant.organizationId ||
                  projectOptions.length === 0
                }
                onChange={(event) =>
                  tenant.selectProject(event.target.value || null)
                }
              >
                {renderProjectOptions()}
              </NativeSelect>
            </div>
          </div>
        )}

        {isResolvingScope ? (
          <LoadingState message={t('Loading model catalog...')} />
        ) : (
          <MaaSCatalogWorkspace scope={scope} />
        )}
      </div>
    </Main>
  )
}

export const Route = createFileRoute('/_authenticated/maas/catalog')({
  component: MaaSCatalogRoute,
})
