import type { ProjectModelGrantListItem, VisibleProject } from '@omnara/sdk'
import { useState } from 'react'

import {
  createResourceCombobox,
  type ResourceComboboxQuery,
} from '@/components/ui/resource-combobox'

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
  { isError, hasNextPage }: ResourceComboboxQuery,
  itemID: (item: T) => string,
  attemptID: string | undefined,
  onChange: () => void,
  preferredID?: string,
) {
  const [draftID, setDraftID] = useState(preferredID)
  const id = attemptID ?? draftID
  const value = items.find((item) => id == null || itemID(item) === id) ?? null
  return {
    value,
    showPicker: isError || hasNextPage || items.some((item) => item !== value),
    onValueChange: (item: T | null) => {
      if (item == null || (value != null && itemID(item) === itemID(value))) return
      setDraftID(itemID(item))
      onChange()
    },
  }
}
