/** @vitest-environment happy-dom */

import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { SkillView } from '@/components/skills/SkillView'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { renderIntegration } from '@/test/integration-render'
import { setupTestRoot } from '@/test/react-act'
import { button, field, waitForUI } from '@/test/secret-editor'

vi.mock('@/components/skills/LazySkillMdEditor', () => ({
  LazySkillMdEditor: ({ value, readOnly }: { value: string; readOnly: boolean }) => (
    <textarea aria-label="Instructions" value={value} readOnly={readOnly} />
  ),
}))

const dom = setupTestRoot()

it('keeps the instructions and replacement upload available when the archive is invalid', async () => {
  const orgId = fakeId('org')
  const skillId = fakeId('skl')
  const instructions = '---\nname: guide\ndescription: A guide.\n---\n\n# Instructions'
  const warning = 'Invalid archive. Upload a new archive.'
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/skills/${skillId}`,
      respond: () =>
        jsonResponse({
          id: skillId,
          org_id: orgId,
          owner: { kind: 'org' },
          name: 'guide',
          revision_id: fakeId('skr'),
          revision: 1,
          description: 'A guide.',
          skill_md: instructions,
          archive_error: warning,
          created_at: '2026-09-28T00:00:00Z',
          updated_at: '2026-09-28T00:00:00Z',
        }),
    },
  ])
  renderIntegration(
    dom.root,
    api,
    <SkillView
      orgId={orgId}
      skillId={skillId}
      permissions={() => ({ canManage: true, canGrant: false })}
      backLink={null}
      onRemoved={vi.fn()}
    />,
  )
  await waitForUI(() => {
    expect(dom.container.querySelector('[role="alert"]')?.textContent).toBe(warning)
  })
  expect(field('Instructions').value).toBe(instructions)
  expect(field('Instructions').readOnly).toBe(true)
  expect(button('Save').disabled).toBe(true)
  act(() => button('Upload new version').click())
  expect(field('Skill files')).toBeDefined()
})
