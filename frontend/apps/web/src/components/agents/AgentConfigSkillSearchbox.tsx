import { useProjectAvailableSkills } from '@omnara/react'
import type { Skill } from '@omnara/sdk'
import { useEffect, useRef, useState } from 'react'

import { PlusIcon } from '@/components/icons'
import { Combobox, ComboboxInput } from '@/components/ui/combobox'
import { ResourceComboboxContent } from '@/components/ui/resource-combobox-content'
import {
  type ResourceComboboxConfig,
  type ResourceComboboxQuery,
  useResourceComboboxRootProps,
} from '@/components/ui/resource-combobox-core'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useTypeaheadSearch } from '@/hooks/use-resource-list'
import { isImeComposing } from '@/lib/ime-composition'
import { skillOwnerLabel } from '@/lib/skills'

type SkillOption = { kind: 'create' } | { kind: 'skill'; skill: Skill; replaces?: Skill }

const CREATE_OPTION: SkillOption = { kind: 'create' }

function optionKey(option: SkillOption) {
  return option.kind === 'create' ? 'create-skill' : option.skill.id
}

function orderOptions(skills: SkillOption[], text: string, canCreate: boolean) {
  if (!canCreate) return skills
  return text.trim() !== '' && skills.length > 0
    ? [...skills, CREATE_OPTION]
    : [CREATE_OPTION, ...skills]
}

function optionLabel(option: SkillOption) {
  return option.kind === 'create' ? 'Create skill' : option.skill.name
}

const skillOptionConfig: ResourceComboboxConfig<SkillOption> = {
  itemKey: optionKey,
  itemLabel: optionLabel,
  renderItem: (option) =>
    option.kind === 'create' ? (
      <span className="flex items-center gap-2 font-medium">
        <PlusIcon className="size-4" />
        Create skill
      </span>
    ) : (
      <span className="flex min-w-0 flex-1 flex-col gap-0.5">
        <span className="flex items-center justify-between gap-3">
          <span className="font-medium">{option.skill.name}</span>
          <span className="text-muted-foreground shrink-0 text-xs">
            {skillOwnerLabel(option.skill)}
          </span>
        </span>
        <span className="text-muted-foreground line-clamp-1 text-xs">
          {option.skill.description}
        </span>
        {option.replaces && (
          <span className="text-warning text-xs">
            Replaces the attached {skillOwnerLabel(option.replaces).toLowerCase()} skill.
          </span>
        )}
      </span>
    ),
  placeholder: 'Search skills…',
}

export function AgentConfigSkillSearchbox({
  orgId,
  projectId,
  active,
  expanded,
  selectedIds,
  attachedSkills,
  attachedQuery,
  onToggle,
  onCreateSkill,
}: {
  orgId: string
  projectId: string
  active: boolean
  expanded: boolean
  selectedIds: ReadonlySet<string>
  attachedSkills: readonly Skill[]
  attachedQuery?: ResourceComboboxQuery
  onToggle: (skill: Skill) => void
  onCreateSkill?: () => void
}) {
  const inputRef = useRef<HTMLInputElement | null>(null)
  const initiallyActive = useRef(active)
  const [popupOpen, setPopupOpen] = useState(true)
  const search = useTypeaheadSearch()
  const query = useProjectAvailableSkills(orgId, projectId, {
    filters: search.filters,
    sort: 'name',
    pageSize: 25,
    enabled: active,
  })
  const attachedByName = new Map(attachedSkills.map((skill) => [skill.name, skill]))
  const skills = useInfiniteQueryItems(query).map(({ skill }): SkillOption => ({
    kind: 'skill',
    skill,
    replaces: selectedIds.has(skill.id) ? undefined : attachedByName.get(skill.name),
  }))
  const options = orderOptions(skills, search.search, onCreateSkill !== undefined)
  const pending =
    attachedQuery !== undefined || search.debouncing || query.isPending || query.isRefetching
  const ready = !pending && !query.isLoadingError && !query.isRefetchError
  const value = skills.filter((option) => selectedIds.has(optionKey(option)))
  const rootProps = useResourceComboboxRootProps(
    skillOptionConfig,
    search,
    ready ? options : [],
    undefined,
  )

  useEffect(() => {
    if (initiallyActive.current) inputRef.current?.focus()
  }, [])

  return (
    <Combobox
      {...rootProps}
      filter={null}
      multiple
      open={active && expanded && popupOpen}
      onOpenChange={(open, details) => {
        if (!open && details.reason === 'item-press') {
          details.cancel()
          return
        }
        setPopupOpen(open)
      }}
      value={value}
      onValueChange={(next) => {
        const nextKeys = new Set(next.map(optionKey))
        const toggled =
          next.find((option) => !selectedIds.has(optionKey(option))) ??
          value.find((option) => !nextKeys.has(optionKey(option)))
        if (toggled?.kind === 'skill') onToggle(toggled.skill)
        else if (toggled) onCreateSkill?.()
      }}
    >
      <ComboboxInput
        ref={inputRef}
        showTrigger={false}
        className="h-9"
        aria-label={skillOptionConfig.placeholder}
        onKeyDown={(event) => {
          if (event.key !== 'Enter' || isImeComposing(event.nativeEvent)) return
          event.preventDefault()
          if (!ready || !event.currentTarget.hasAttribute('aria-activedescendant')) {
            event.preventBaseUIHandler()
          }
        }}
        placeholder={active && query.isPending ? 'Loading skills…' : skillOptionConfig.placeholder}
      />
      <ResourceComboboxContent
        config={skillOptionConfig}
        pending={pending}
        emptyMessage="No available skills found."
        query={attachedQuery ?? query}
      />
    </Combobox>
  )
}
