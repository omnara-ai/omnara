import type { ProjectModelGrantListItem, VisibleProject } from '@omnara/sdk'
import { use, useEffect } from 'react'

import {
  createResourceCombobox,
  type ResourceComboboxQuery,
} from '@/components/ui/resource-combobox'

import { AssistantSetupExpanded } from './assistant-launch-context'

export const ProjectPicker = createResourceCombobox<VisibleProject>({
  itemKey: (project) => project.id,
  itemLabel: (project) => project.name,
  placeholder: 'Choose project',
})
export const ModelPicker = createResourceCombobox<ProjectModelGrantListItem>({
  itemKey: (item) => item.model.id,
  itemLabel: (item) => `${item.model.provider_config}/${item.model.name}`,
  placeholder: 'Choose model',
})

function useChoicePages(query: ResourceComboboxQuery, needsMore: boolean) {
  const expanded = use(AssistantSetupExpanded)
  const { hasNextPage, isError, isFetching, isPending, fetchNextPage } = query
  const loadMore = expanded && needsMore && hasNextPage && !isError
  useEffect(() => {
    if (loadMore && !isFetching) fetchNextPage()
  }, [loadMore, isFetching, fetchNextPage])
  return {
    loading: isPending || loadMore,
    complete: !isPending && !isError && !hasNextPage,
  }
}

export function useAssistantChoice<T>(
  items: T[],
  query: ResourceComboboxQuery,
  {
    itemID,
    eligible,
    id,
    onChange,
  }: {
    itemID: (item: T) => string
    eligible: (item: T) => boolean
    id?: string
    onChange: (id: string) => void
  },
) {
  const options = items.filter(eligible)
  const selected = id == null ? options[0] : items.find((item) => itemID(item) === id)
  const value = selected != null && eligible(selected) ? selected : null
  const pages = useChoicePages(query, options.length === 0 || selected == null)
  return {
    value,
    options,
    loading: pages.loading,
    empty: pages.complete && options.length === 0,
    onValueChange: (item: T | null) => {
      if (item == null || (value != null && itemID(item) === itemID(value))) return
      onChange(itemID(item))
    },
  }
}
