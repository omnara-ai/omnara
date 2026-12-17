import { Link, type LinkComponentProps } from '@tanstack/react-router'

import { usePreferredAgentViewPath } from '@/lib/agent-view-mode'

export function PreferredAgentLink({
  projectId,
  agentId,
  search,
  ...props
}: Omit<LinkComponentProps, 'to' | 'params' | 'search'> & {
  projectId: string
  agentId: string
  search?: { config?: boolean }
}) {
  const to = usePreferredAgentViewPath()
  return <Link to={to} params={{ projectId, agentId }} search={search} {...props} />
}
