import type { ProjectModelGrantListItem, VisibleProject } from '@omnara/sdk'
import { use, useEffect, useState } from 'react'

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

export function useAssistantChoice<T>(
  items: T[],
  query: ResourceComboboxQuery,
  {
    itemID,
    eligible,
    attemptID,
    preferredID,
    onChange,
  }: {
    itemID: (item: T) => string
    eligible: (item: T) => boolean
    attemptID?: string
    preferredID?: string
    onChange: () => void
  },
) {
  const [draftID, setDraftID] = useState(attemptID ?? preferredID)
  const id = attemptID ?? draftID
  const options = items.filter(eligible)
  const selected = id == null ? options[0] : items.find((item) => itemID(item) === id)
  const value = selected != null && eligible(selected) ? selected : null
  const { isError, isFetching, hasNextPage, fetchNextPage } = query
  const expanded = use(AssistantSetupExpanded)
  const needsPage = expanded && hasNextPage && (options.length === 0 || selected == null)
  useEffect(() => {
    if (needsPage && !isFetching && !isError) fetchNextPage()
  }, [needsPage, isFetching, isError, fetchNextPage])
  return {
    value,
    options,
    loading: !isError && (query.isPending || needsPage),
    empty: !isError && !query.isPending && !hasNextPage && options.length === 0,
    showPicker: isError || hasNextPage || options.some((item) => item !== value),
    onValueChange: (item: T | null) => {
      if (item == null || (value != null && itemID(item) === itemID(value))) return
      setDraftID(itemID(item))
      onChange()
    },
  }
}
