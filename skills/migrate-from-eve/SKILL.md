---
name: migrate-from-eve
description: Migrate an agent project from Eve (eve.dev) to Omnara. Use when the user asks to migrate from Eve to Omnara, port an agent/ directory to Omnara configs, or run /migrate-from-eve.
---

# Migrate from Eve to Omnara

Migrate an existing [Eve](https://eve.dev) project (`agent/` directory or
`agents/<name>/agent/` workspace) to Omnara: create the matching Omnara
profiles, skills, secrets, memory stores, schedules, and integrations, port any
TypeScript tools to Omnara custom tools or an MCP server, and verify a live run.

Keep the original Eve files intact until the user confirms the migrated Omnara
agent works.

- If the Omnara MCP server is attached (tools such as `whoami`,
  `profiles_create`, and `agents_launch`), use the Omnara MCP tools for every
  step they cover instead of the CLI. Call `whoami` first; if it fails with an
  authorization error, ask the user to complete Omnara browser authorization for
  the MCP server, then call `whoami` again before continuing.
- Otherwise use `npx omnara` (`--json` to parse IDs). Run
  `npx omnara <command> --help` or check
  [docs.omnara.com](https://docs.omnara.com) if a command fails.
- Ask clarifying questions in one concise message with clear defaults, then wait
  for the reply.

## 1. Connect to Omnara

Run `npx omnara whoami`. If not logged in, start `npx omnara login` without
piping its output, keep it running while the user approves, and immediately send
the user both the printed URL and verification code. Do not continue until
`npx omnara whoami` succeeds.

Select the target org and project:
- List orgs with `npx omnara whoami --json` and projects with
  `npx omnara projects list --org <org-id> --json`.
- If there is one org and one project (or a project named `Default` or an
  existing selection in `npx omnara config`), use it and tell the user; ask only
  if ambiguous.
- Save the selection:

```sh
npx omnara config --org <org-id> --project <project-id>
```

Check available models and pools:

```sh
npx omnara grant models list --json
npx omnara grant pools list --json
```

## 2. Inventory the Eve project

Inspect the repository before asking questions or creating resources. Identify
whether this is a single-agent project (`agent/`) or a multi-agent workspace
(`agents/<name>/agent/`), and catalog every populated slot:

| Eve path | What to read |
| --- | --- |
| `agent/instructions.md`, `instructions.ts`, `instructions/` | System prompt (static Markdown or dynamic builder) |
| `agent/agent.ts` | `defineAgent({ model, modelOptions, compaction, approval, limits, tool })` |
| `agent/tools/*.ts` | `defineTool` / `defineWorkflowTool` — filename = tool name, Zod `inputSchema`, `approval`, `availableInSubagents`, `tool: "deferred"`, `execute()` logic |
| `agent/connections/*.ts` | `defineMcpClientConnection`, `defineOpenAPIConnection`, `defineDynamic`, auth (`app` vs `user`), per-connection `approval` |
| `agent/skills/*.md` or `agent/skills/<name>/SKILL.md` | Skill name, description, body, and any bundled files |
| `agent/subagents/<name>/` | Declared subagent `agent.ts` (`description`, `model`), instructions, tools, connections, skills, nested subagents; check if root built-in `agent` tool is enabled (`tool !== false`) |
| `agent/sandbox/` | `sandbox.ts` provider/image config and `sandbox/workspace/**` seed files |
| `agent/channels/*.ts` | Slack, Discord, GitHub, Web Chat (`useEveAgent` / framework routes), or Chat SDK adapters |
| `agent/schedules/*` | Static `.md` / `defineSchedule` crons (`content` or `run`) and `defineDynamicSchedules` |
| `agent/memory/`, `agent/hooks/`, `agent/instrumentation/`, `evals/` | Persistent memory usage, lifecycle hooks, OTel exporters, eval suites |

Ignore `*.test.*`, `*.spec.*`, and `__tests__/` inside `agent/`.

## 3. Confirm migration decisions

Share a short inventory of what you found and ask only the decisions that cannot
be inferred safely, in one message with defaults:

1. **Models:** Map each Eve model (e.g. `anthropic/claude-opus-5.5`) to a
   granted model in the Omnara project (or confirm adding a BYO provider key via
   `omnara model-providers create`).
2. **Tools in `agent/tools/`:** Eve runs `tools/*.ts` in-process in Node.js.
   Choose how to run them with Omnara:
   - **Omnara custom tools (default):** Declare `type: custom` in `agent.yaml`
     and run a small TypeScript worker using `createCustomToolWorker` from
     `@omnara/sdk` (driven by an Omnara event webhook or SSE + periodic
     `worker.check()`). Keeps existing `lib/`, DB clients, and `process.env`
     access unchanged.
   - **MCP server:** Expose the tools from an HTTP MCP server and wire it under
     `mcp:` in `agent.yaml`.
   - **Machine commands:** If a tool only wraps shell commands or local scripts,
     drop it and let the agent use `run_command` directly.
3. **Sandbox / machines:** Use `default-pool` (default) if the agent uses Eve's
   sandbox, a custom pool / BYO machine if it needs custom images or internal
   network access, or no `machine_sources` if the agent has no sandbox usage.
4. **Channels & schedules:** Confirm which channels (Slack, Discord, GitHub, or
   web app UI) and cron schedules should be wired up now.

Wait for the user's reply before creating remote resources or editing app code.

## 4. Concept mapping

Use this reference when translating Eve concepts to Omnara:

| Eve | Omnara | Notes |
| --- | --- | --- |
| `agent/instructions.md` | `instruction:` in `agent.yaml` | Concatenate `instructions/` files in order. For dynamic `instructions.ts`, pass per-launch `config_source` or update mid-conversation via `POST /agents/{id}/config`. |
| `agent/agent.ts` (`model`, `modelOptions`, `compaction`) | `model:` (`provider_config`, `name`, `reasoning.effort`, `cache_retention`, `context_window_tokens`, `default_max_output_tokens`) | Omnara compacts automatically when approaching `context_window_tokens`. |
| `agent/tools/<name>.ts` | `tools.<name>` (`type: custom`) + `@omnara/sdk` `createCustomToolWorker`, or an MCP server | Convert Zod `inputSchema` to JSON Schema (`z.toJSONSchema(schema)` in Zod v4 or `zod-to-json-schema`). |
| `tool: "deferred"` | `deferred: true` on the tool or MCP server | Implicitly enables Omnara's `tool_search` (replaces `eve__search` / `eve__tool`). |
| `approval`: `never()` / `always()` | `permission: { mode: always_allow \| always_ask \| always_deny }` | Omnara has three static per-tool modes. Map `once()` / `auto()` / custom functions to `always_ask` for risky actions or `always_allow` with server-side policy checks in your custom-tool handler. |
| `availableInSubagents: false` | Omit the tool from subagent profiles | Declared subagent profiles define their own explicit tool list. |
| `agent/connections/<name>.ts` (`defineMcpClientConnection`) | `mcp.<name>` in `agent.yaml` + secret (`bearer`, `oauth`, or `sigv4`) | Server names cannot contain underscores (`a-z0-9-`). MCP credentials stay on Omnara workers, never on machines. |
| `defineOpenAPIConnection` | Wrap as an MCP server or custom tools | Omnara does not ingest raw OpenAPI specs directly into `agent.yaml`. |
| `agent/skills/` | Omnara skills (`omnara skills create`, `skl_…`) attached under `skills:` | Each skill needs `<name>/SKILL.md` with frontmatter `name` (lowercase hyphenated, matching folder) and `description`. |
| `agent/subagents/<name>/` | Create a profile per subagent, then reference under `subagents.<key>: { type: profile, profile: <name> }` | Create child profiles *before* parent profiles. Subagents share the parent's attached machines. |
| Built-in `agent` tool (root copy) | `subagents.fork: { type: self }` | Set `max_subagents` and `max_depth` on the parent config. |
| `agent/sandbox/` + built-in bash/file tools | `machine_sources: [{ machine_pool_name: default-pool, cwd: /workspace }]` | Automatically enables `run_command`, process tools, machine tools, and `storage_upload`/`storage_download`. Seed `sandbox/workspace/**` via a custom pool image/startup script, `git_credentials`, or a memory store. |
| `agent/memory/` | `memory_stores:` in `agent.yaml` (`omnara memory-stores create`) | Mounted at `/memory/<store-name>/` via `storage_read`, `storage_write`, `storage_search`, `storage_list`. |
| `agent/channels/slack.ts`, `discord.ts`, `github.ts` | Native project integrations (`slack_thread`, `discord_thread`, `github_pr`) | Launchers automatically add provider tools, subscriptions, and interaction handlers. |
| `agent/channels/web.ts` (`useEveAgent`) / other Chat SDK channels | Custom integration via `@omnara/sdk` (`createAgent`, `createAgentInput` with `actor`, `openAgentEventStream`, `listAgentInteractions` / `resolveAgentInteraction`) | See `/integrations/custom-integrations` and `/events/streaming`. |
| `agent/schedules/*.md` / `defineSchedule` | `omnara crons create` (or integration scheduled threads for Slack/Discord) | Dynamic schedules (`defineDynamicSchedules`) map to built-in `create_scheduled_message`, `list_scheduled_messages`, `delete_scheduled_message`, and `get_current_time` tools. |
| `agent/hooks/` | Project event webhooks (`POST /event-webhooks`) | Subscribe to `agent_input`, `model_output`, `tool_result`, `context_checkpoint`, `tool_call_update`. |
| `agent/instrumentation/` | Project OTel exporters (`POST /otel-exporters`) | Supports OTLP/HTTP, Langfuse, Braintrust, and LangSmith; pass W3C `traceparent` on launch/input to join caller traces. |

## 5. Provision Omnara resources

Create prerequisites in dependency order before creating agent profiles:

1. **Secrets** (for MCP auth, `secret_env_overlay`, or BYO model providers):
   - Project-scoped generic secret:
     ```sh
     npx omnara secrets create \
       --owner-kind project \
       --owner-project-id <project-id> \
       --name <secret-name> \
       --material-kind generic \
       --material-value "<value>" \
       --json
     ```
   - MCP OAuth secret (opens browser to authorize):
     ```sh
     npx omnara secrets mcp-oauth \
       --owner-kind project \
       --owner-project-id <project-id> \
       --name <secret-name> \
       --mcp-url <https://mcp.example.com/mcp> \
       --json
     ```
   - Never commit secret values into `agent.yaml` or git. Reference them by
     `sec_…` ID.
2. **Skills:** For each skill in `agent/skills/`, ensure it is in a folder
   `<skill-name>/SKILL.md` with valid frontmatter (`name` matching folder name,
   `description`), then upload it as a project-owned skill (so no extra grant is
   needed):
   ```sh
   npx omnara skills create \
     --owner-kind project \
     --owner-project-id <project-id> \
     --archive <path-to-skill-dir> \
     --json
   ```
   Collect each returned `skl_…` ID.
3. **Memory stores** (if the agent uses persistent cross-session files or
   `agent/memory/`):
   ```sh
   npx omnara memory-stores create \
     --name <store-name> \
     --description "<purpose>" \
     --agent-access read_write \
     --json
   ```
   Upload any initial files with `npx omnara memory-stores files upload`.
4. **Subagent profiles first, then root profile(s):**
   Write `omnara/<agent-name>.yaml` (or `./agent.yaml` for a single agent) using
   valid Omnara `version: v1` YAML. Remember:
   - Do not redundantly list default machine tools (`run_command`,
     `read_process`, etc.) unless overriding their permissions or disabling
     them.
   - Add `web_search: {}`, `web_fetch: {}`, and `ask_question: {}` explicitly if
     the Eve agent used web search, web fetch, or human questions.
   - Check if a profile already exists (`npx omnara profiles list --name <name> --json`),
     then create or update it:
     ```sh
     npx omnara profiles create --name <name> --file <yaml-path> --json
     # or if it already exists:
     npx omnara profiles update <profile-id> --file <yaml-path> --json
     ```

## 6. Port custom tools, channels, and schedules

1. **Custom tools worker** (when `agent/tools/*.ts` were migrated as
   `type: custom` tools):
   - Install `@omnara/sdk` (and `standardwebhooks` if using webhooks).
   - Keep the existing `execute` implementations and shared `lib/` imports, and
     wire them into `createCustomToolWorker({ client, path: { orgID, projectID }, tools })`.
   - Trigger `worker.handle(update)` from a signature-verified Omnara event
     webhook (`tool_call_update`) or SSE stream, and run periodic
     `worker.check()` recovery passes so missed updates are never stranded.
   - Return `{ outcome: 'succeeded', content_blocks: [{ type: 'structured_data', value: result }] }`
     (or `outcome: 'failed'` with a text explanation).
   - Handle `CustomToolDeliveryError` for non-idempotent side effects by
     persisting and retrying only result delivery, not re-running the action.
2. **Web UI / custom channels:** Replace `useEveAgent` or custom channel glue
   with `@omnara/sdk`:
   - `sdk.createAgent` (with `Idempotency-Key` and optional `initial_input` +
     `actor`)
   - `sdk.createAgentInput` for follow-ups (`delivery_mode: 'queued'` or
     `'steering'`)
   - `openAgentEventStream` with `stream_deltas: true` for live streaming and
     automatic `Last-Event-ID` resume
   - `sdk.listAgentInteractions` and `sdk.resolveAgentInteraction` for approvals
     and `ask_question` prompts
3. **Native integrations (Slack, Discord, GitHub):** Guide the user through
   `npx omnara integrations create` and `npx omnara integrations slack` /
   `configure`, then bind the migrated profile ID to the integration's launcher.
4. **Schedules:** Create cron triggers with `npx omnara crons create` (or
   integration scheduled threads for Slack/Discord channels).

## 7. Verify the migration

1. Launch a test agent from the new profile:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<simple test prompt>" --json
   ```
2. If you built a custom-tool worker, start it and verify a turn that exercises
   at least one custom tool, one MCP tool (if configured), and one approval
   gate (if configured).
3. Wait for the agent or inspect its timeline:
   ```sh
   npx omnara agents wait <agent-id> --json
   npx omnara agents events list <agent-id> --json
   ```
4. Share the conversation link
   `https://app.omnara.com/projects/<project-id>/agents/<agent-id>` and a concise
   summary of:
   - Every Omnara resource created (profiles, secrets, skills, memory stores,
     crons, integrations) and generated files in the repo.
   - Anything that still needs manual follow-up (e.g., OAuth consent, rotating
     prod secrets, replacing Eve-only `evals/`, or deploying the custom-tool
     worker).
   - A note that the original `agent/` files were left untouched so the user can
     remove them once satisfied.
