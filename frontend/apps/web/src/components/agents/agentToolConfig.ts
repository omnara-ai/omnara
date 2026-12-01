import { Validator } from '@cfworker/json-schema'
import type { ToolCatalogEntry } from '@omnara/sdk'

import type { BasicTool } from '@/components/agents/AgentConfigToolsField'

export function toolConfigValid(tool: BasicTool, schema?: ToolCatalogEntry['config_schema']) {
  return (
    tool.configDraft === undefined &&
    (schema == null
      ? tool.config === undefined
      : new Validator(schema, '2020-12').validate(tool.config ?? {}).valid)
  )
}
