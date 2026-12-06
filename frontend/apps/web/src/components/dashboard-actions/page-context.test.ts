import { describe, expect, it, vi } from 'vitest'

import { dashboardPageContext } from './page-context'

const home = {
  agent_id: 'agent-home',
  name: 'Assistant',
  can_operate: true,
  scope: {
    org_id: 'org-home',
    project_id: 'project-home',
    org_name: 'Home',
    project_name: 'Default',
  },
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
      docked: false,
      viewedOrg: { id: 'org-home', name: 'Other', role: 'owner', created_at: '' },
      selection: home,
    })
    expect(context).toContain(
      JSON.stringify({
        surface: 'assistant panel, floating over the page from the bottom-right corner',
        pathname: '/projects/project-other/agents/agent-other',
        route: '/projects/$projectId/agents/$agentId',
        viewed_organization: { id: 'org-home', name: 'Other' },
        resources: { projectId: 'project-other', agentId: 'agent-other' },
        assistant_home: {
          organization_id: 'org-home',
          project_id: 'project-home',
          agent_id: 'agent-home',
        },
      }),
    )
    expect(context).toContain('What the user sees:\n# Reviewer\nbutton "Send message"')
    expect(context).not.toMatch(/credential|private|token=|accessToken/)
  })

  it.each([
    undefined,
    { id: 'another-org', name: 'Other', role: 'member' as const, created_at: '' },
  ])('withholds context outside the selected organization', (viewedOrg) => {
    const snapshot = vi.fn()
    const context = dashboardPageContext({
      pathname: '/onboarding',
      route: '/onboarding',
      params: {},
      snapshot,
      docked: true,
      viewedOrg,
      selection: home,
    })
    expect(context).toBe('')
    expect(snapshot).not.toHaveBeenCalled()
  })
})
