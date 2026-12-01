import type { ToolCatalogEntry } from '@omnara/sdk'
import { z } from 'zod'

import type { BasicTool } from '@/components/agents/AgentConfigToolsField'

export function toolWithConfigDraft(tool: BasicTool, schema?: ToolCatalogEntry['config_schema']) {
  if (tool.configDraft !== undefined) return tool
  const required = z.array(z.string()).safeParse(schema?.required)
  if (!required.success || !required.data.some((key) => !Object.hasOwn(tool.config ?? {}, key)))
    return tool
  return {
    ...tool,
    configDraft: tool.config === undefined ? '' : JSON.stringify(tool.config, null, 2),
  }
}
