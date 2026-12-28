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
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import type { AxiosRequestConfig } from 'axios'
import { beforeEach, describe, expect, test, vi } from 'vitest'

import { api } from '@/lib/api'

import type {
  AdminCatalogModel,
  AdminEndpointBinding,
  AdminModelProduct,
  AdminModelRevision,
  AdminRevisionReadiness,
} from '../api'
import {
  EditBindingDialog,
  type EditableAdminEndpointBinding,
} from '../edit-dialogs'
import { MaaSAdminWorkspace } from '../index'
import {
  resolvePublishedPriceRevisionId,
  type AdminPriceRevision,
} from '../p2-api'

vi.mock('@/lib/api', () => ({
  api: {
    get: vi.fn(),
    post: vi.fn(),
    patch: vi.fn(),
  },
}))

const mockedApi = vi.mocked(api)

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

const baseBinding: EditableAdminEndpointBinding = {
  id: 200,
  public_id: 'bnd_01',
  revision_id: 100,
  operation_scenarios: JSON.stringify([
    { operation: 'chat', scenario: 'default' },
  ]),
  channel_id: 5,
  upstream_model: 'gpt-4o-2024-11-20',
  protocol: 'openai',
  plugin_version_id: 0,
  config_fingerprint: 'b'.repeat(64),
  status: 'active',
  version: 2,
  created_at: 1700000000,
  updated_at: 1700000000,
}

const makeCostPrice = (
  overrides: Partial<AdminPriceRevision>
): AdminPriceRevision => ({
  id: 700,
  public_id: 'prc_cost_default',
  kind: 'cost',
  target_type: 'endpoint_binding',
  target_id: 200,
  revision: 'v1',
  expression: 'P * 2 + C * 6',
  expression_version: 'v1',
  unit: 'token',
  currency: 'USD',
  quota_per_unit: 500000,
  rounding_mode: 'half_up',
  min_charge_quota: 0,
  max_cost_per_operation: 0,
  source: 'manual',
  evidence_ref: '',
  effective_from: 1700000000,
  status: 'published',
  version: 1,
  created_at: 1700000000,
  updated_at: 1700000000,
  ...overrides,
})

describe('MaaS endpoint binding cost-price targets, execution_config, and published routing lock', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  test('resolvePublishedPriceRevisionId supports single and multi target_type arrays with target_id filtering', async () => {
    const revCost = makeCostPrice({
      id: 701,
      public_id: 'prc_cost_rev_100',
      target_type: 'model_revision',
      target_id: 100,
    })
    const bndCost = makeCostPrice({
      id: 702,
      public_id: 'prc_cost_bnd_200',
      target_type: 'endpoint_binding',
      target_id: 200,
    })
    const otherBndCost = makeCostPrice({
      id: 703,
      public_id: 'prc_cost_bnd_999',
      target_type: 'endpoint_binding',
      target_id: 999,
    })

    // Array of target types resolves both model_revision and endpoint_binding from paginated API
    mockedApi.get.mockResolvedValue({
      data: {
        success: true,
        data: {
          items: [revCost, bndCost, otherBndCost],
          total: 3,
          page: 1,
          size: 100,
        },
      },
    })

    await expect(
      resolvePublishedPriceRevisionId(
        'prc_cost_rev_100',
        'cost',
        ['model_revision', 'endpoint_binding'],
        []
      )
    ).resolves.toBe(701)

    await expect(
      resolvePublishedPriceRevisionId(
        'prc_cost_bnd_200',
        'cost',
        [
          { target_type: 'endpoint_binding', target_id: 200 },
          { target_type: 'model_revision', target_id: 100 },
        ],
        []
      )
    ).resolves.toBe(702)

    // Foreign endpoint_binding target_id is rejected immediately
    await expect(
      resolvePublishedPriceRevisionId(
        'prc_cost_bnd_999',
        'cost',
        [
          { target_type: 'endpoint_binding', target_id: 200 },
          { target_type: 'model_revision', target_id: 100 },
        ],
        []
      )
    ).resolves.toBeNull()

    // Single string target_type with targetId rejects endpoint_binding cost price
    await expect(
      resolvePublishedPriceRevisionId(
        'prc_cost_bnd_200',
        'cost',
        'model_revision',
        [bndCost],
        undefined,
        100
      )
    ).resolves.toBeNull()
  })

  test('CreateBinding resolves manual model_revision cost price public_id while EditBindingDialog accepts both model_revision and endpoint_binding', async () => {
    const product: AdminModelProduct = {
      id: 1,
      public_id: 'prod_1',
      product_key: 'openai',
      name: 'OpenAI',
      developer_key: 'openai',
      recommended_model_id: 10,
      status: 'active',
      version: 1,
      created_at: 1700000000,
      updated_at: 1700000000,
    }
    const model: AdminCatalogModel = {
      id: 10,
      public_id: 'mdl_1',
      public_model_id: 'gpt-4o',
      product_id: 1,
      preview_revision_id: 0,
      active_revision_id: 0,
      visibility: 'public',
      status: 'active',
      version: 1,
      created_at: 1700000000,
      updated_at: 1700000000,
    }
    const revision: AdminModelRevision = {
      id: 100,
      public_id: 'rev_100',
      catalog_model_id: 10,
      revision: 'v1',
      capability_schema:
        '{"operations":[{"operation":"chat","scenario":"default"}]}',
      schema_version: 1,
      schema_hash: 'a'.repeat(64),
      lifecycle: 'validated',
      version: 1,
      created_at: 1700000000,
      updated_at: 1700000000,
    }
    const readiness: AdminRevisionReadiness = {
      revision_id: 'rev_100',
      lifecycle: 'validated',
      callable: false,
      checks: {},
      not_ready_reasons: [],
    }
    const revCost = makeCostPrice({
      id: 711,
      public_id: 'prc_cost_for_rev_100',
      target_type: 'model_revision',
      target_id: 100,
    })
    const page2RevCost = makeCostPrice({
      id: 712,
      public_id: 'prc_cost_rev_page2',
      target_type: 'model_revision',
      target_id: 100,
    })
    const bndCost = makeCostPrice({
      id: 713,
      public_id: 'prc_cost_for_bnd_200',
      target_type: 'endpoint_binding',
      target_id: 200,
    })
    const foreignBndCost = makeCostPrice({
      id: 714,
      public_id: 'prc_cost_for_bnd_999',
      target_type: 'endpoint_binding',
      target_id: 999,
    })

    mockedApi.get.mockImplementation(
      (url: string, config?: AxiosRequestConfig) => {
        if (url === '/api/maas/v1/admin/model-products') {
          return Promise.resolve({
            data: {
              success: true,
              data: { items: [product], total: 1, page: 1, size: 20 },
            },
          })
        }
        if (url === '/api/maas/v1/admin/catalog-models') {
          return Promise.resolve({
            data: {
              success: true,
              data: { items: [model], total: 1, page: 1, size: 20 },
            },
          })
        }
        if (url === '/api/maas/v1/admin/catalog-models/mdl_1/revisions') {
          return Promise.resolve({
            data: {
              success: true,
              data: { items: [revision], total: 1, page: 1, size: 20 },
            },
          })
        }
        if (url === '/api/maas/v1/admin/model-revisions/rev_100/bindings') {
          return Promise.resolve({
            data: {
              success: true,
              data: {
                items: [baseBinding as AdminEndpointBinding],
                total: 1,
                page: 1,
                size: 20,
              },
            },
          })
        }
        if (url === '/api/maas/v1/admin/model-revisions/rev_100/readiness') {
          return Promise.resolve({
            data: { success: true, data: readiness },
          })
        }
        if (url === '/api/maas/v1/admin/channels') {
          return Promise.resolve({
            data: { success: true, data: { items: [], total: 0 } },
          })
        }
        if (url === '/api/maas/v1/admin/price-revisions') {
          const params = (config?.params ?? {}) as Record<string, unknown>
          if (
            params.kind === 'cost' &&
            params.target_type === 'model_revision' &&
            params.target_id === 100
          ) {
            return Promise.resolve({
              data: {
                success: true,
                data: {
                  items: [revCost, page2RevCost],
                  total: 2,
                  page: 1,
                  size: 100,
                },
              },
            })
          }
          return Promise.resolve({
            data: {
              success: true,
              data: {
                items: [revCost, bndCost, foreignBndCost],
                total: 3,
                page: 1,
                size: 100,
              },
            },
          })
        }
        return Promise.reject(new Error(`Unexpected GET ${url}`))
      }
    )

    mockedApi.post.mockResolvedValueOnce({
      data: {
        success: true,
        data: { ...baseBinding, id: 205, cost_price_revision_id: 712 },
      },
    })
    mockedApi.patch.mockResolvedValueOnce({
      data: {
        success: true,
        data: { ...baseBinding, cost_price_revision_id: 711, version: 3 },
      },
    })

    const queryClient = createTestQueryClient()
    render(
      <QueryClientProvider client={queryClient}>
        <MaaSAdminWorkspace
          canRead
          canWrite
          canPublish
          canReadBilling
          canWriteBilling
          canPublishBilling
        />
      </QueryClientProvider>
    )

    // CreateBinding resolves manual model_revision cost price public_id (and queries target_type=model_revision, target_id=100)
    fireEvent.click(
      await screen.findByRole('button', { name: /Add Endpoint Binding/i })
    )
    fireEvent.change(await screen.findByLabelText('Channel ID'), {
      target: { value: '5' },
    })
    fireEvent.change(screen.getByLabelText('Upstream Model'), {
      target: { value: 'gpt-4o-new' },
    })
    fireEvent.change(
      screen.getByLabelText('Cost Price Revision Public ID (Optional)'),
      { target: { value: 'prc_cost_rev_page2' } }
    )
    fireEvent.click(
      screen
        .getAllByRole('button', { name: /Add Endpoint Binding/i })
        .at(-1) as HTMLElement
    )

    await waitFor(() => {
      expect(mockedApi.post).toHaveBeenCalledWith(
        '/api/maas/v1/admin/model-revisions/rev_100/bindings',
        expect.objectContaining({
          cost_price_revision_id: 712,
        }),
        expect.any(Object)
      )
    })

    // EditBindingDialog dropdown includes BOTH binding #200 cost price AND revision #100 cost price, excluding foreign binding #999
    expect(await screen.findByText('gpt-4o-2024-11-20')).toBeInTheDocument()
    const editBtns = screen.getAllByRole('button', { name: 'Edit' })
    fireEvent.click(editBtns[2])

    const editCostSelect = await screen.findByLabelText(
      'Cost Price Revision ID'
    )
    expect(editCostSelect).toHaveTextContent('prc_cost_for_rev_100')
    expect(editCostSelect).toHaveTextContent('prc_cost_for_bnd_200')
    expect(editCostSelect).not.toHaveTextContent('prc_cost_for_bnd_999')

    fireEvent.change(editCostSelect, { target: { value: '711' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }))

    await waitFor(() => {
      expect(mockedApi.patch).toHaveBeenCalledWith(
        '/api/maas/v1/admin/endpoint-bindings/bnd_01',
        expect.objectContaining({
          cost_price_revision_id: 711,
          expected_version: 2,
        }),
        expect.any(Object)
      )
    })
  })

  test('EditBindingDialog pre-fills execution_config, sends {} when explicitly cleared, and omits when initially empty', () => {
    const onSubmit = vi.fn()
    const bindingWithConfig: EditableAdminEndpointBinding = {
      ...baseBinding,
      execution_config: '{"timeout_sec":30,"mode":"fast"}',
    }

    const { rerender } = render(
      <EditBindingDialog
        binding={bindingWithConfig}
        canWrite
        isPending={false}
        onClose={() => {}}
        onSubmit={onSubmit}
      />
    )

    const execTextarea = screen.getByLabelText(
      'Execution Config (Optional JSON)'
    ) as HTMLTextAreaElement
    expect(execTextarea.value).toBe(
      JSON.stringify({ timeout_sec: 30, mode: 'fast' }, null, 2)
    )

    // Clearing non-empty execution_config sends execution_config: {}
    fireEvent.change(execTextarea, { target: { value: '   ' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }))

    expect(onSubmit).toHaveBeenCalledTimes(1)
    expect(onSubmit.mock.calls[0]?.[0]).toMatchObject({
      execution_config: {},
    })

    // Initially empty execution_config omitted when left empty
    onSubmit.mockClear()
    const bindingWithoutConfig: EditableAdminEndpointBinding = {
      ...baseBinding,
      public_id: 'bnd_02',
      execution_config: '',
    }
    rerender(
      <EditBindingDialog
        binding={bindingWithoutConfig}
        canWrite
        isPending={false}
        onClose={() => {}}
        onSubmit={onSubmit}
      />
    )

    const emptyTextarea = screen.getByLabelText(
      'Execution Config (Optional JSON)'
    ) as HTMLTextAreaElement
    expect(emptyTextarea.value).toBe('')
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }))

    expect(onSubmit).toHaveBeenCalledTimes(1)
    expect(onSubmit.mock.calls[0]?.[0]).not.toHaveProperty('execution_config')
  })

  test('EditBindingDialog locks routing fields when revisionLifecycle is published while allowing status and billing edits', () => {
    const onSubmit = vi.fn()
    const revCost = makeCostPrice({
      id: 720,
      public_id: 'prc_cost_rev_pub',
      target_type: 'model_revision',
      target_id: 100,
    })

    render(
      <EditBindingDialog
        binding={{
          ...baseBinding,
          execution_config: '{"timeout_sec":45}',
        }}
        revisionLifecycle='published'
        costPriceRevisions={[revCost]}
        canWrite
        canWriteBilling
        canPublish
        isPending={false}
        onClose={() => {}}
        onSubmit={onSubmit}
      />
    )

    expect(screen.getByLabelText('Upstream Model')).toBeDisabled()
    expect(screen.getByLabelText('Protocol')).toBeDisabled()
    expect(
      screen.getByLabelText('Execution Config (Optional JSON)')
    ).toBeDisabled()

    // Status, Cost Price, Max Cost, and Subsidy remain editable
    const statusSelect = screen.getByLabelText('Status')
    const costSelect = screen.getByLabelText('Cost Price Revision ID')
    const maxCostInput = screen.getByLabelText('Max Cost Per Operation (Quota)')
    const subsidyCheckbox = screen.getByRole('checkbox', {
      name: 'Subsidy Approved (allow negative margin)',
    })
    expect(statusSelect).not.toBeDisabled()
    expect(costSelect).not.toBeDisabled()
    expect(maxCostInput).not.toBeDisabled()
    expect(subsidyCheckbox).not.toBeDisabled()

    fireEvent.change(statusSelect, { target: { value: 'disabled' } })
    fireEvent.change(costSelect, { target: { value: '720' } })
    fireEvent.change(maxCostInput, { target: { value: '9000' } })
    fireEvent.click(subsidyCheckbox)
    fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }))

    expect(onSubmit).toHaveBeenCalledTimes(1)
    const submitted = onSubmit.mock.calls[0]?.[0] as Record<string, unknown>
    expect(submitted).toMatchObject({
      status: 'disabled',
      cost_price_revision_id: 720,
      max_cost_per_operation: 9000,
      subsidy_approved: 1,
    })
    expect(submitted).not.toHaveProperty('upstream_model')
    expect(submitted).not.toHaveProperty('protocol')
    expect(submitted).not.toHaveProperty('operation_scenarios')
    expect(submitted).not.toHaveProperty('execution_config')
  })

  test('preserves selectedRevision cost-price target_id filter and published routing lock after paginating revisions off page 1', async () => {
    const product: AdminModelProduct = {
      id: 1,
      public_id: 'prod_1',
      product_key: 'openai',
      name: 'OpenAI',
      developer_key: 'openai',
      recommended_model_id: 10,
      status: 'active',
      version: 1,
      created_at: 1700000000,
      updated_at: 1700000000,
    }
    const model: AdminCatalogModel = {
      id: 10,
      public_id: 'mdl_1',
      public_model_id: 'gpt-4o',
      product_id: 1,
      preview_revision_id: 0,
      active_revision_id: 0,
      visibility: 'public',
      status: 'active',
      version: 1,
      created_at: 1700000000,
      updated_at: 1700000000,
    }
    const page1Rev: AdminModelRevision = {
      id: 100,
      public_id: 'rev_100',
      catalog_model_id: 10,
      revision: 'v1',
      capability_schema:
        '{"operations":[{"operation":"chat","scenario":"default"}]}',
      schema_version: 1,
      schema_hash: 'a'.repeat(64),
      lifecycle: 'validated',
      version: 1,
      created_at: 1700000000,
      updated_at: 1700000000,
    }
    const page2Rev: AdminModelRevision = {
      ...page1Rev,
      id: 121,
      public_id: 'rev_121',
      revision: 'v21',
      lifecycle: 'draft',
    }
    const rev100Cost = makeCostPrice({
      id: 731,
      public_id: 'prc_cost_rev_100_only',
      target_type: 'model_revision',
      target_id: 100,
    })
    const rev121Cost = makeCostPrice({
      id: 732,
      public_id: 'prc_cost_rev_121_foreign',
      target_type: 'model_revision',
      target_id: 121,
    })

    let currentLifecycle: 'validated' | 'published' = 'validated'
    mockedApi.get.mockImplementation(
      (url: string, config?: AxiosRequestConfig) => {
        if (url === '/api/maas/v1/admin/model-products') {
          return Promise.resolve({
            data: {
              success: true,
              data: { items: [product], total: 1, page: 1, size: 20 },
            },
          })
        }
        if (url === '/api/maas/v1/admin/catalog-models') {
          return Promise.resolve({
            data: {
              success: true,
              data: { items: [model], total: 1, page: 1, size: 20 },
            },
          })
        }
        if (url === '/api/maas/v1/admin/catalog-models/mdl_1/revisions') {
          const page = Number(
            ((config?.params ?? {}) as Record<string, unknown>).page ?? 1
          )
          return Promise.resolve({
            data: {
              success: true,
              data: {
                items: [
                  page === 1
                    ? { ...page1Rev, lifecycle: currentLifecycle }
                    : page2Rev,
                ],
                total: 25,
                page,
                size: 20,
              },
            },
          })
        }
        if (url === '/api/maas/v1/admin/model-revisions/rev_100/bindings') {
          return Promise.resolve({
            data: {
              success: true,
              data: {
                items: [baseBinding as AdminEndpointBinding],
                total: 1,
                page: 1,
                size: 20,
              },
            },
          })
        }
        if (url === '/api/maas/v1/admin/model-revisions/rev_100/readiness') {
          return Promise.resolve({
            data: {
              success: true,
              data: {
                revision_id: 'rev_100',
                lifecycle: currentLifecycle,
                callable: true,
                checks: {},
                not_ready_reasons: [],
              } satisfies AdminRevisionReadiness,
            },
          })
        }
        if (url === '/api/maas/v1/admin/channels') {
          return Promise.resolve({
            data: { success: true, data: { items: [], total: 0 } },
          })
        }
        if (url === '/api/maas/v1/admin/price-revisions') {
          return Promise.resolve({
            data: {
              success: true,
              data: {
                items: [rev100Cost, rev121Cost],
                total: 2,
                page: 1,
                size: 100,
              },
            },
          })
        }
        return Promise.reject(new Error(`Unexpected GET ${url}`))
      }
    )

    mockedApi.post.mockImplementation((url: string) => {
      if (url === '/api/maas/v1/admin/model-revisions/rev_100/publish') {
        currentLifecycle = 'published'
        return Promise.resolve({
          data: {
            success: true,
            data: { ...page1Rev, lifecycle: 'published', version: 2 },
          },
        })
      }
      return Promise.reject(new Error(`Unexpected POST ${url}`))
    })

    const queryClient = createTestQueryClient()
    render(
      <QueryClientProvider client={queryClient}>
        <MaaSAdminWorkspace
          canRead
          canWrite
          canPublish
          canReadBilling
          canWriteBilling
          canPublishBilling
          requestPublishProof={async () => 'proof_tok_1'}
        />
      </QueryClientProvider>
    )

    // Page 1 auto-selects rev_100; publish it, then paginate revisions to page 2
    const publishBtn = await screen.findByRole('button', {
      name: /Publish Revision/i,
    })
    fireEvent.click(publishBtn)
    await waitFor(() => {
      expect(mockedApi.post).toHaveBeenCalledWith(
        '/api/maas/v1/admin/model-revisions/rev_100/publish',
        { expected_version: 1 },
        expect.any(Object)
      )
    })

    const revPagination = screen.getByTestId('maas-revisions-pagination')
    fireEvent.click(revPagination.querySelectorAll('button')[1] as HTMLElement)
    expect(await screen.findByText('v21')).toBeInTheDocument()

    // Add Endpoint Binding on off-page rev_100 still only shows rev_100's cost price (not rev_121's)
    fireEvent.click(
      screen.getByRole('button', { name: /Add Endpoint Binding/i })
    )
    const addCostSelect = await screen.findByLabelText('Cost Price Revision ID')
    expect(addCostSelect).toHaveTextContent('prc_cost_rev_100_only')
    expect(addCostSelect).not.toHaveTextContent('prc_cost_rev_121_foreign')
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))

    // Edit Endpoint Binding on off-page published rev_100 locks routing fields
    const editBtns = screen.getAllByRole('button', { name: 'Edit' })
    fireEvent.click(editBtns[2] as HTMLElement)
    expect(await screen.findByLabelText('Upstream Model')).toBeDisabled()
    expect(screen.getByLabelText('Protocol')).toBeDisabled()
    expect(
      screen.getByLabelText('Execution Config (Optional JSON)')
    ).toBeDisabled()
  })
})
