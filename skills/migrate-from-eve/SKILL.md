---
name: migrate-from-eve
description: Migrate an Eve (eve.dev) project to Omnara. Use when the user asks to migrate from Eve to Omnara, port an agent/ directory to Omnara, or run /migrate-from-eve.
---

# Migrate from Eve to Omnara

Port an [Eve](https://eve.dev) project (`agent/` or `agents/<name>/agent/`) to
Omnara profiles, skills, secrets, memory stores, schedules, and integrations,
then verify a live turn. Leave the original Eve files intact until the user
confirms the migration works.

- If the Omnara MCP server is attached (`whoami`, `profiles_create`,
  `agents_launch`), use its tools instead of the CLI. Call `whoami` first; if
  unauthorized, ask the user to authorize the MCP server and retry before
  continuing.
- Otherwise use `npx omnara` (`--json` to parse IDs). Use
  `npx omnara <cmd> --help` or [docs.omnara.com](https://docs.omnara.com) on
  errors.

## 1. Connect to Omnara

Run `npx omnara whoami`. If not logged in, start `npx omnara login` without
piping output, keep it running, and immediately send the user the printed URL
and code. Wait until `npx omnara whoami` succeeds.

Select the org and project (`npx omnara whoami --json`,
`npx omnara projects list --org <org-id> --json`; ask only if ambiguous), save
the selection, and inspect granted models and pools:

```sh
npx omnara config --org <org-id> --project <project-id>
npx omnara grant models list --json
npx omnara grant pools list --json
```

## 2. Inventory the Eve project

Read all populated slots under `agent/` (or `agents/<name>/agent/`), ignoring
`*.test.*`, `*.spec.*`, and `__tests__/`:

- `instructions.md` / `instructions.ts` / `instructions/`
- `agent.ts` (`model`, `modelOptions`, `compaction`, `approval`, `limits`, `tool`)
- `tools/*.ts` (`defineTool` / `defineWorkflowTool`, Zod `inputSchema`, `approval`, `availableInSubagents`, `tool: "deferred"`)
- `connections/*.ts` (`defineMcpClientConnection`, `defineOpenAPIConnection`, `defineDynamic`, auth, `approval`)
- `skills/` (`.md` or `<name>/SKILL.md`)
- `subagents/<name>/` and whether root `agent` copy tool is enabled (`tool !== false`)
- `sandbox/` (`sandbox.ts`, `sandbox/workspace/**`)
- `channels/` (Slack, Discord, GitHub, Web Chat / `useEveAgent`, Chat SDK)
- `schedules/` (`.md`, `defineSchedule`, `defineDynamicSchedules`)
- `memory/`, `hooks/`, `instrumentation/`, `evals/`

## 3. Confirm decisions

Summarize what you found and ask only unresolved choices in one message with
defaults, then wait for the reply:

1. **Models:** Map each Eve model to a granted Omnara model (or add a BYO
   provider key).
2. **`agent/tools/*.ts`:** Default to Omnara `type: custom` tools served by a
   TypeScript `createCustomToolWorker` (`@omnara/sdk`) so existing `lib/` and
   DB access stay in the app; alternatives are an HTTP MCP server or dropping
   shell-wrapper tools in favor of `run_command`.
3. **Machines:** Default to `default-pool` if the agent uses a sandbox, custom
   pool / BYO machine if needed, or omit `machine_sources` if unused.
4. **Channels & schedules:** Confirm which integrations and crons to wire now.

## 4. Mapping reference

| Eve | Omnara |
| --- | --- |
| `instructions.md` / `instructions/` | `instruction:` in `agent.yaml` (for dynamic `instructions.ts`, pass `config_source` at launch or `POST /agents/{id}/config`) |
| `agent.ts` (`model`, `modelOptions`, `compaction`) | `model:` (`provider_config`, `name`, `reasoning.effort`, `cache_retention`, `context_window_tokens`) |
| `tools/<name>.ts` | `tools.<name>` (`type: custom`, convert Zod `inputSchema` to JSON Schema) + `createCustomToolWorker`, or `mcp:` |
| `tool: "deferred"` / `eve__search` | `deferred: true` (auto-enables `tool_search`) |
| `approval` (`never()`, `always()`, `once()`, `auto()`) | `permission.mode`: `always_allow`, `always_ask`, or `always_deny` (map `once()`/`auto()`/predicates to `always_ask` or handler-side checks) |
| `connections/<name>.ts` (MCP) | `mcp.<name>` (`a-z0-9-`, no underscores) + secret (`bearer`, `oauth`, `sigv4`); credentials stay on Omnara workers |
| `defineOpenAPIConnection` | Wrap as an MCP server or custom tools |
| `skills/` | `omnara skills create` (`<name>/SKILL.md` with matching frontmatter `name` + `description`) → `skills: [skl_…]` |
| `subagents/<name>/` & built-in `agent` tool | `subagents.<key>: { type: profile, profile: <name> }` & `{ type: self }` + `max_subagents`, `max_depth` (subagents share parent machines) |
| `sandbox/` + bash/file tools | `machine_sources: [{ machine_pool_name: default-pool, cwd: /workspace }]` (auto-adds `run_command`, process/machine/storage transfer tools; seed `sandbox/workspace/**` via image/startup script, `git_credentials`, or memory store) |
| `memory/` | `omnara memory-stores create` → `memory_stores:` (`/memory/<store-name>/`) |
| `channels/` (Slack, Discord, GitHub) | Native `omnara integrations` (`slack_thread`, `discord_thread`, `github_pr`) |
| `channels/web.ts` (`useEveAgent`) / other channels | `@omnara/sdk`: `createAgent`, `createAgentInput` (with `actor`), `openAgentEventStream`, `listAgentInteractions` / `resolveAgentInteraction` |
| `schedules/` (`defineSchedule`, `defineDynamicSchedules`) | `omnara crons create` (or integration scheduled threads); dynamic schedules → `create_scheduled_message` / `list_scheduled_messages` / `delete_scheduled_message` |
| `hooks/` & `instrumentation/` | Project `POST /event-webhooks` & `POST /otel-exporters` |

## 5. Provision resources & port code

Create prerequisites in order:

1. **Secrets:** `npx omnara secrets create --owner-kind project --owner-project-id <project-id> --name <name> --material-kind generic --material-value "<val>" --json` (or `npx omnara secrets mcp-oauth` for OAuth MCP). Never commit secret values.
2. **Skills:** `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <skill-dir> --json`.
3. **Memory stores:** `npx omnara memory-stores create --name <name> --agent-access read_write --json` (+ `files upload` for seed files).
4. **Profiles (subagents first, then root):** Write `version: v1` YAML configs (omit default machine tools unless changing permissions; add `web_search`, `web_fetch`, `ask_question` explicitly if used). Check `npx omnara profiles list --name <name> --json`, then `profiles create --name <name> --file <path> --json` or `profiles update <id> --file <path> --json`.
5. **Custom tools & callers:** Install `@omnara/sdk` (and `standardwebhooks` for webhooks). Wrap `agent/tools/*.ts` in `createCustomToolWorker` fed by `tool_call_update` webhooks/SSE plus periodic `worker.check()`, and handle `CustomToolDeliveryError` for non-idempotent actions. Update web/channel callers to `@omnara/sdk`.
6. **Integrations & crons:** Wire `omnara integrations` and `omnara crons create`.

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --json
   ```
2. Check events (`npx omnara agents events list <agent-id> --json`) to confirm
   tools, approvals, and subagents work.
3. Share `https://app.omnara.com/projects/<project-id>/agents/<agent-id>`, list
   created resources/files and any manual follow-ups, and note that original
   `agent/` files remain untouched.
