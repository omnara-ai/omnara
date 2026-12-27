import { describe, expect, it, vi } from 'vitest'

import { dashboardPageContext } from './page-context'

const home = {
  assistantOrgID: 'org-home',
  assistant: { agent_id: 'agent-home', project_id: 'project-home' },
}

describe('dashboard page context', () => {
  it('describes the current project in the selected organization without query data', () => {
    const params = {
      projectId: 'project-other',
      agentId: 'agent-other',
      accessToken: 'credential',
      search: '?token=secret',
      document: '<private DOM>',
    }
    const context = dashboardPageContext({
      pathname: '/projects/project-other/agents/agent-other?token=secret#private',
      route: '/projects/$projectId/agents/$agentId',
      params,
      snapshot: () => '# Reviewer\nbutton "Send message"',
      viewedOrg: { id: 'org-home', name: 'Other', role: 'owner', created_at: '' },
      ...home,
    })
    expect(context).toContain('project-other')
    expect(context).toContain('# Reviewer')
    expect(context).not.toMatch(/credential|private|token=|accessToken/)
  })

  it.each([
    undefined,
    { id: 'another-org', name: 'Other', role: 'member' as const, created_at: '' },
  ])('withholds context outside the assistant organization', (viewedOrg) => {
    const snapshot = vi.fn()
    const context = dashboardPageContext({
      pathname: '/onboarding',
      route: '/onboarding',
      params: {},
      snapshot,
      viewedOrg,
      ...home,
    })
    expect(context).toBe('')
    expect(snapshot).not.toHaveBeenCalled()
  })
})
