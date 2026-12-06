import { createContext } from 'react'

import type { PagePointer } from '../dashboard-actions/page-actions'

export interface AssistantSurface {
  setDock: (element: HTMLElement | null) => void
  point: (pointer: PagePointer | null) => void
  follow: () => void
}

export const AssistantContext = createContext<AssistantSurface>({
  setDock: () => undefined,
  point: () => undefined,
  follow: () => undefined,
})
