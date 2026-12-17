/** @vitest-environment happy-dom */

import { act } from 'react'
import { expect, it, onTestFinished } from 'vitest'

import { OverflowTooltip } from '@/components/ui/overflow-tooltip'
import { setupTestRoot } from '@/test/react-act'
import { translateTextNodes } from '@/test/translate-text-nodes'

const dom = setupTestRoot()

it('closes after a browser translator rewrites the tooltip text', () => {
  const animations = document.createElement('style')
  animations.textContent = `
    [data-slot='tooltip-content'] { animation-name: tooltip-open; }
    [data-slot='tooltip-content'][data-state='closed'] { animation-name: tooltip-closed; }
  `
  document.head.append(animations)
  onTestFinished(() => {
    animations.remove()
  })
  act(() => {
    dom.root.render(
      <OverflowTooltip>
        <button type="button" style={{ overflowX: 'hidden' }}>
          openai/gpt-5.6-sol · omnara-openrouter
        </button>
      </OverflowTooltip>,
    )
  })
  const trigger = dom.container.querySelector('button')
  if (!trigger) throw new Error('Missing tooltip trigger')
  Object.defineProperty(trigger, 'scrollWidth', { value: 200 })
  Object.defineProperty(trigger, 'clientWidth', { value: 100 })

  act(() => {
    trigger.focus()
  })
  const content = document.querySelector('[data-slot="tooltip-content"]')
  if (!content?.textContent.includes('omnara-openrouter')) throw new Error('Missing tooltip text')
  translateTextNodes(content)

  expect(() => {
    act(() => {
      trigger.blur()
    })
  }).not.toThrow()
  expect(document.querySelector('[data-slot="tooltip-content"]')).not.toBeNull()
})
