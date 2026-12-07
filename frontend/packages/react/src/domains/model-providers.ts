import {
  type ConfiguredModel,
  type CreateConfiguredModelRequest,
  type CreateModelProviderConfigRequest,
  type DiscoveredModelPricing,
  type DiscoveredProviderModel,
  type ListModelProviderConfigsData,
  type ModelCatalog,
  type ModelProviderConfig,
  type OmnaraClient,
  sdk,
  type UpdateConfiguredModelRequest,
  type UpdateModelProviderConfigRequest,
} from '@omnara/sdk'
import {
  getModelCatalogOptions,
  getModelCatalogQueryKey,
  getModelProviderConfigOptions,
  getModelProviderConfigQueryKey,
  listConfiguredModelsInfiniteOptions,
  listModelProviderConfigsInfiniteOptions,
  listModelProviderConfigsQueryKey,
} from '@omnara/sdk/tanstack'
import {
  type QueryClient,
  useInfiniteQuery,
  useMutation,
  useQueries,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query'
import { useEffect } from 'react'

import { useOmnaraClient } from '../omnara-client'
import {
  DEFAULT_LIST_PAGE_SIZE,
  type ListFilters,
  type ListSort,
  type PaginatedListOptions,
  paginatedListOptions,
} from './list-options'
import { cursorPaginated } from './pagination'
import { generatedQueryKey } from './query-keys'

export type ModelProviderListFilters = ListFilters<ListModelProviderConfigsData>
export type ModelProviderListSort = ListSort<ListModelProviderConfigsData>
export type ModelProviderListOptions = PaginatedListOptions<ListModelProviderConfigsData>

export function useModelProviders(orgID: string, options?: ModelProviderListOptions) {
  const client = useOmnaraClient()
  const list = paginatedListOptions<ListModelProviderConfigsData>(options)
  return useInfiniteQuery({
    ...cursorPaginated(
      listModelProviderConfigsInfiniteOptions({
        path: { orgID },
        query: list.query,
        client,
      }),
    ),
    enabled: list.enabled,
  })
}

export function useModelProvider(orgID: string, modelProviderConfigID: string) {
  const client = useOmnaraClient()
  return useQuery({
    ...getModelProviderConfigOptions({ path: { orgID, modelProviderConfigID }, client }),
    enabled: modelProviderConfigID !== '',
  })
}

// Probing a catalog calls the provider, so a fetched or seeded catalog is reused for a while.
// A failed probe goes stale quickly, so fixing the credential clears the warning on the next look.
function modelCatalogStaleTime(query: { state: { data?: ModelCatalog } }) {
  return query.state.data?.status === 'failed' ? 15 * 1000 : 5 * 60 * 1000
}

/**
 * The provider's live model catalog. Every fetch probes the provider's /models
 * endpoint, so keep it disabled until the catalog is actually needed.
 */
export function useModelCatalog(
  orgID: string,
  modelProviderConfigID: string,
  options?: { enabled?: boolean },
) {
  const client = useOmnaraClient()
  return useQuery({
    ...getModelCatalogOptions({ path: { orgID, modelProviderConfigID }, client }),
    enabled: (options?.enabled ?? true) && modelProviderConfigID !== '',
    staleTime: modelCatalogStaleTime,
  })
}

export interface ModelPricingLookup {
  pricingFor: (
    modelProviderConfigID: string,
    providerModelSlug: string,
  ) => DiscoveredModelPricing | undefined
  isPending: boolean
}

function escapeRegExp(value: string) {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

export function catalogPricing(
  models: DiscoveredProviderModel[],
  slug: string,
): DiscoveredModelPricing | undefined {
  const exact = models.find((model) => model.slug === slug)
  if (exact) return exact.pricing
  const dated = new RegExp(`^${escapeRegExp(slug)}-\\d+$`)
  return models.find((model) => model.pricing && dated.test(model.slug))?.pricing
}

export function useClusterModelPricing(orgID: string, enabled = true): ModelPricingLookup {
  const client = useOmnaraClient()
  const providersQuery = useModelProviders(orgID, { pageSize: 100, enabled })
  const { fetchNextPage, hasNextPage, isError, isFetching } = providersQuery
  useEffect(() => {
    if (!enabled || !hasNextPage || isFetching || isError) return
    void fetchNextPage()
  }, [enabled, fetchNextPage, hasNextPage, isError, isFetching])
  const clusterProviders = (providersQuery.data?.pages ?? [])
    .flatMap((page) => page.data)
    .filter((provider) => provider.management_kind === 'cluster')
  const catalogs = useQueries({
    queries: clusterProviders.map((provider) => ({
      ...getModelCatalogOptions({ path: { orgID, modelProviderConfigID: provider.id }, client }),
      staleTime: modelCatalogStaleTime,
      enabled,
    })),
  })
  const catalogByProvider = new Map<string, DiscoveredProviderModel[]>()
  clusterProviders.forEach((provider, index) => {
    catalogByProvider.set(provider.id, catalogs[index]?.data?.models ?? [])
  })
  return {
    pricingFor: (modelProviderConfigID, providerModelSlug) =>
      catalogPricing(catalogByProvider.get(modelProviderConfigID) ?? [], providerModelSlug),
    isPending:
      enabled &&
      (providersQuery.isPending ||
        (hasNextPage && !isError) ||
        catalogs.some((catalog) => catalog.isPending)),
  }
}

export function useConfiguredModels(
  orgID: string,
  modelProviderConfigID: string,
  options?: { enabled?: boolean; pageSize?: number },
) {
  const client = useOmnaraClient()
  return useInfiniteQuery({
    ...cursorPaginated(
      listConfiguredModelsInfiniteOptions({
        path: { orgID, modelProviderConfigID },
        query: { limit: options?.pageSize ?? DEFAULT_LIST_PAGE_SIZE },
        client,
      }),
    ),
    enabled: (options?.enabled ?? true) && modelProviderConfigID !== '',
  })
}

export interface ModelOption {
  model: ConfiguredModel
  provider: ModelProviderConfig
}

async function fetchConfiguredModelsForProvider(
  client: OmnaraClient,
  orgID: string,
  provider: ModelProviderConfig,
) {
  const models: ModelOption[] = []
  let cursor: string | undefined

  do {
    const { data: page } = await sdk.listConfiguredModels({
      client,
      path: { orgID, modelProviderConfigID: provider.id },
      query: { cursor },
    })
    models.push(...page.data.map((model) => ({ model, provider })))
    cursor = page.next_cursor ?? undefined
  } while (cursor)

  return models
}

/**
 * Every configured model across the given provider configs, sorted by
 * provider then model name. Keyed like a generated listConfiguredModels key
 * (plus a local suffix) so invalidateConfiguredModels reaches it; the
 * provider IDs in the key refetch the aggregate when the provider list
 * changes.
 */
export function useConfiguredModelOptions(orgID: string, providers: ModelProviderConfig[]) {
  const client = useOmnaraClient()
  return useQuery({
    queryKey: [
      { _id: 'listConfiguredModels', baseUrl: client.getConfig().baseUrl, path: { orgID } },
      'options',
      providers.map((provider) => provider.id),
    ],
    queryFn: async () => {
      const models = (
        await Promise.all(
          providers.map((provider) => fetchConfiguredModelsForProvider(client, orgID, provider)),
        )
      ).flat()

      return models.sort((left, right) => {
        const providerName = left.provider.name.localeCompare(right.provider.name)
        return providerName || left.model.name.localeCompare(right.model.name)
      })
    },
    enabled: providers.length > 0,
  })
}

/**
 * Invalidate configured-model lists across every provider config in the org,
 * including aggregation caches shaped like generated listConfiguredModels
 * keys (useConfiguredModelOptions above and app-level equivalents).
 */
function invalidateConfiguredModels(queryClient: QueryClient, orgID: string) {
  return queryClient.invalidateQueries({
    predicate: (query) => {
      const entry = generatedQueryKey(query)
      return entry?._id === 'listConfiguredModels' && entry.path?.orgID === orgID
    },
  })
}

export function useCreateModelProvider(orgID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (body: CreateModelProviderConfigRequest) => {
      const { data } = await sdk.createModelProviderConfig({
        path: { orgID },
        body,
        client,
      })
      return data
    },
    onSuccess: async (data) => {
      // Creation already probes the catalog; seed it so the model picker doesn't probe again.
      queryClient.setQueryData(
        getModelCatalogQueryKey({
          path: { orgID, modelProviderConfigID: data.config.id },
          client,
        }),
        data.model_catalog,
      )
      await queryClient.invalidateQueries({
        queryKey: listModelProviderConfigsQueryKey({ path: { orgID }, client }),
      })
    },
  })
}

/**
 * The target provider config is picked inside the create dialog, so it stays
 * a mutation variable rather than hook scope.
 */
export function useCreateConfiguredModel(orgID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({
      modelProviderConfigID,
      ...body
    }: CreateConfiguredModelRequest & { modelProviderConfigID: string }) => {
      const { data } = await sdk.createConfiguredModel({
        client,
        path: { orgID, modelProviderConfigID },
        body,
      })
      return data
    },
    onSuccess: async () => {
      await invalidateConfiguredModels(queryClient, orgID)
    },
  })
}

export function useUpdateModelProvider(orgID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({
      modelProviderConfigID,
      ...body
    }: UpdateModelProviderConfigRequest & { modelProviderConfigID: string }) => {
      const { data } = await sdk.updateModelProviderConfig({
        path: { orgID, modelProviderConfigID },
        body,
        client,
      })
      return data
    },
    onSuccess: async (_data, { modelProviderConfigID }) => {
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: listModelProviderConfigsQueryKey({ path: { orgID }, client }),
        }),
        queryClient.invalidateQueries({
          queryKey: getModelProviderConfigQueryKey({
            path: { orgID, modelProviderConfigID },
            client,
          }),
        }),
        queryClient.invalidateQueries({
          queryKey: getModelCatalogQueryKey({
            path: { orgID, modelProviderConfigID },
            client,
          }),
        }),
      ])
    },
  })
}

export function useDeleteModelProvider(orgID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (modelProviderConfigID: string) => {
      const { data } = await sdk.deleteModelProviderConfig({
        path: { orgID, modelProviderConfigID },
        client,
      })
      return data
    },
    onSuccess: async () => {
      await queryClient.invalidateQueries({
        queryKey: listModelProviderConfigsQueryKey({ path: { orgID }, client }),
      })
      await invalidateConfiguredModels(queryClient, orgID)
    },
  })
}

export function useUpdateConfiguredModel(orgID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({
      modelProviderConfigID,
      configuredModelID,
      ...body
    }: UpdateConfiguredModelRequest & {
      modelProviderConfigID: string
      configuredModelID: string
    }) => {
      const { data } = await sdk.updateConfiguredModel({
        path: { orgID, modelProviderConfigID, configuredModelID },
        body,
        client,
      })
      return data
    },
    onSuccess: async () => {
      await invalidateConfiguredModels(queryClient, orgID)
    },
  })
}

export function useDeleteConfiguredModel(orgID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({
      modelProviderConfigID,
      configuredModelID,
    }: {
      modelProviderConfigID: string
      configuredModelID: string
    }) => {
      const { data } = await sdk.deleteConfiguredModel({
        path: { orgID, modelProviderConfigID, configuredModelID },
        client,
      })
      return data
    },
    onSuccess: async () => {
      await invalidateConfiguredModels(queryClient, orgID)
    },
  })
}
