/** @vitest-environment happy-dom */

import { act } from 'react'
import { expect, it } from 'vitest'

import { SkillFileTree } from '@/components/skills/SkillFileTree'
import { setupTestRoot } from '@/test/react-act'

const dom = setupTestRoot()

it('shows the skill files as a folder tree', () => {
  act(() => {
    dom.root.render(
      <SkillFileTree
        files={[
          { path: 'scripts/deploy.sh', size: 120 },
          { path: 'SKILL.md', size: 64 },
          { path: 'reference/flags.md', size: 300 },
        ]}
      />,
    )
  })

  expect(fileTreeRows()).toEqual(['reference', 'flags.md', 'scripts', 'deploy.sh', 'SKILL.md'])

  const scripts = [...dom.container.querySelectorAll('button')].find(
    (folder) => folder.textContent === 'scripts',
  )
  expect(scripts?.getAttribute('aria-expanded')).toBe('true')
  act(() => {
    scripts?.click()
  })
  expect(scripts?.getAttribute('aria-expanded')).toBe('false')
  expect(fileTreeRows()).toEqual(['reference', 'flags.md', 'scripts', 'SKILL.md'])
})

function fileTreeRows() {
  return [...dom.container.querySelectorAll('[aria-label="Skill files"] li')].map(
    (row) => row.querySelector(':scope > button, :scope > span')?.textContent,
  )
}
