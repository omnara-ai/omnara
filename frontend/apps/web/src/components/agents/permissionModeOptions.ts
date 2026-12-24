import type { ToolPermissionMode } from '@omnara/sdk'
import type { ComponentType, SVGProps } from 'react'

import {
  CheckCircleIcon,
  CircleHelp,
  HandRaisedIcon,
  NoSymbolIcon,
  XCircleIcon,
} from '@/components/icons'

type Icon = ComponentType<SVGProps<SVGSVGElement>>

export interface PermissionModeOption {
  value: string
  label: string
  description?: string
  icon: Icon
}

const modeIcons = new Map<string, Icon>([
  ['always_allow', CheckCircleIcon],
  ['always_ask', HandRaisedIcon],
  ['always_deny', XCircleIcon],
])

const hiddenMode = 'always_deny'

export function permissionModeOptions(
  modes: readonly ToolPermissionMode[] | undefined,
  ...selectable: (string | undefined)[]
): PermissionModeOption[] {
  const shown = new Set(selectable)
  return (modes ?? [])
    .filter((mode) => mode.name !== hiddenMode || shown.has(mode.name))
    .map((mode) => ({
      value: mode.name,
      label: mode.label,
      description: mode.description,
      icon: modeIcons.get(mode.name) ?? CircleHelp,
    }))
}

export function savedPermissionOption(mode: string): PermissionModeOption {
  const label = mode.charAt(0).toUpperCase() + mode.slice(1).replaceAll('_', ' ')
  return { value: mode, label, icon: modeIcons.get(mode) ?? CircleHelp }
}

export const disabledPermissionOption: PermissionModeOption = {
  value: 'disabled',
  label: 'Disabled',
  description: 'Hide this tool from the agent.',
  icon: NoSymbolIcon,
}
