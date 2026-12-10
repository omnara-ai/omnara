---
name: migrate-from-eve
description: Migrate an Eve (eve.dev) project to Omnara. Use when the user asks to migrate from Eve to Omnara, port an agent/ directory to Omnara, or run /migrate-from-eve.
---

# Migrate from Eve to Omnara

Port an [Eve](https://eve.dev) project (`agent/` or `agents/<name>/agent/`) to
Omnara profiles, skills, secrets, memory stores, schedules, and integrations,
then verify a live turn. Leave original Eve files intact until the user confirms
the migration works.

- If the Omnara MCP server is attached (`whoami`, `profiles_create`,
  `agents_launch`) **and** targets the user's chosen deployment (Cloud vs
  self-hosted), use its tools for every step they cover (call `whoami` first;
  if unauthorized, ask the user to authorize the MCP server and retry before
  continuing). Use `npx omnara` (`--json` to parse IDs) for steps the MCP
  server does not cover (such as skill uploads, memory stores, and
  `secrets mcp-oauth`).
- Otherwise use `npx omnara` (`--json` to parse IDs). Use
  `npx omnara <cmd> --help` or [docs.omnara.com](https://docs.omnara.com) on
  errors.

## 1. Choose target and connect to Omnara

First confirm whether the user is migrating to **Omnara Cloud** (default:
`<api-url>` = `https://api.omnara.com/v1`, `<web-origin>` =
`https://app.omnara.com`) or a **self-hosted** deployment (`<api-url>` =
`<origin>/api/v1`, `<web-origin>` = `<origin>`).

Run `npx omnara config` to check current URLs and check the shell for
`OMNARA_API_KEY`, `OMNARA_API_URL`, `OMNARA_ISSUER_URL`, or `OMNARA_PROJECT_ID`
overrides (without printing secret values; `omnara config` hides
`OMNARA_API_KEY` and `logout` only clears the saved file). Unset any conflicting
env vars. If switching targets (Cloud ↔ self-hosted), clear the saved token
before changing URLs and logging in so the previous deployment's token is never
sent to the new origin:

```sh
npx omnara logout
npx omnara config --api-url <api-url> --issuer-url <web-origin>
npx omnara login
```

If already pointed at the chosen target with no conflicting env vars, run
`npx omnara whoami`; if not logged in, run `npx omnara login`. Always start
`npx omnara login` without piping output, keep it running, and immediately send
the user the printed URL and code. Wait until `npx omnara whoami` succeeds.

Note that `omnara config` only configures the CLI—it does not export
`OMNARA_API_URL` to app processes. Keep `<api-url>` for SDK `baseUrl` /
`OMNARA_API_URL` and `<web-origin>` for conversation links.

Select the org and project (`npx omnara whoami --json`,
`npx omnara projects list --org <org-id> --json`; ask only if ambiguous), save
the selection, and list what is actually granted (do not assume
`omnara-openrouter` or `default-pool` exist on self-hosted instances):

```sh
npx omnara config --org <org-id> --project <project-id>
npx omnara grant models list --json
npx omnara grant pools list --json
```

## 2. Inventory the Eve project

Read all populated slots under `agent/` (or `agents/<name>/agent/`), ignoring
`*.test.*`, `*.spec.*`, and `__tests__/`:

- `instructions.md` / `instructions.ts` / `instructions/` (note `role: "system"` vs `role: "user"` or tenant-controlled modules)
- `agent.ts` (`model`, `modelOptions`, `compaction`, `approval`, `limits`, `tool`)
- `tools/*.ts` (`defineTool` / `defineWorkflowTool`, Zod `inputSchema`, `approval`, `availableInSubagents`, `tool: "deferred"`)
- `connections/*.ts` (`defineMcpClientConnection`, `defineOpenAPIConnection`, `defineDynamic`, `principalType: "app"` vs `"user"`, `approval`)
- `skills/` (`.md` or `<name>/SKILL.md`)
- `subagents/<name>/` and whether root `agent` copy tool is enabled (`tool !== false`)
- `sandbox/` (`sandbox.ts`, `sandbox/workspace/**`)
- `channels/` (Slack, Discord, GitHub, Web Chat / `useEveAgent`, Chat SDK)
- `schedules/` (`.md`, `defineSchedule`, `defineDynamicSchedules`)
- `memory/`, `hooks/` (blocking pre-turn/auth hooks vs observers), `instrumentation/`, `evals/`

## 3. Confirm decisions

Summarize what you found and ask only unresolved choices in one message with
defaults, then wait for the reply:

1. **Models:** Map each Eve model to a granted Omnara model (or add a BYO
   provider key).
2. **`agent/tools/*.ts`:** Default to Omnara `type: custom` tools served by a
   TypeScript `createCustomToolWorker` (`@omnara/sdk`) so existing `lib/`,
   authorization checks, and DB access stay in the app; alternative is an HTTP
   MCP server. Keep constrained script/command wrappers as custom tools—do not
   replace them with unrestricted `run_command`.
3. **Machines:** Default to a granted sandbox pool (`default-pool` if listed)
   when the agent uses a sandbox, a custom pool / BYO machine if needed, or omit
   `machine_sources` if unused.
4. **Channels & schedules:** Confirm which integrations and crons to wire now.

## 4. Mapping reference

| Eve | Omnara |
| --- | --- |
| `instructions.md` / `instructions/` | Put only trusted system rules in `instruction:`. Send `role: "user"` or tenant-controlled text as agent input, never promoted into `instruction`. For dynamic system prompts, pass per-launch `config_source` or `POST /agents/{id}/config`. |
| `agent.ts` (`model`, `modelOptions`, `compaction`) | `model:` (`provider_config`, `name`, `reasoning.effort`, `cache_retention`, `context_window_tokens`) |
| `tools/<name>.ts` | `tools.<name>` (`type: custom`, convert Zod `inputSchema` to JSON Schema) + `createCustomToolWorker`, or `mcp:`. Authorize every action from the trusted `agentID`, never from a model-supplied ID alone. |
| `tool: "deferred"` / `eve__search` | `deferred: true` (auto-enables `tool_search`) |
| `approval` (`never()`, `always()`, `once()`, `auto()`) | `permission.mode`: `always_allow`, `always_ask`, or `always_deny` (map `once()`/`auto()`/predicates to `always_ask` or handler-side checks) |
| `connections/<name>.ts` (MCP, `principalType: "app"`) | `mcp.<name>` (`a-z0-9-`, no underscores) + secret (`bearer`, `oauth`, `sigv4`); credentials stay on Omnara workers |
| `connections/<name>.ts` (`principalType: "user"`) | One agent per user with per-launch derived `config_source` referencing that user's secret ID, or backend custom tools (never swap per-user MCP secrets mid-conversation on a shared agent) |
| `defineOpenAPIConnection` | Wrap as an MCP server or custom tools |
| `skills/` | `omnara skills create` (`<name>/SKILL.md` with matching frontmatter `name` + `description`) → `skills: [skl_…]` |
| `subagents/<name>/` & built-in `agent` tool | `subagents.<key>: { type: profile, profile: <name> }` & `{ type: self }` + `max_subagents`, `max_depth`. Because `type: self` copies parent custom tools, use a restricted `type: profile` child instead whenever any tool sets `availableInSubagents: false`. |
| `sandbox/` + bash/file tools | `machine_sources` (auto-adds `run_command`, process/machine/storage transfer tools; seed `sandbox/workspace/**` via image/startup script, `git_credentials`, or memory store) |
| `memory/` | `omnara memory-stores create` → `memory_stores:` (`/memory/<store-name>/`) for shared/project memory. For private per-user/per-tenant memory, use an authorized custom tool or attach a per-tenant store via derived `config_source` (`actor` does not partition memory stores). |
| `channels/` (Slack, Discord, GitHub) | Native `omnara integrations` (`slack_thread`, `discord_thread`, `github_pr`) |
| `channels/web.ts` (`useEveAgent`) / other channels | `@omnara/sdk` (use an org API key when supplying `actor`): verify thread ownership, `createAgent` once per conversation (without `initial_input`), persist mapping, then `createAgentInput` (every message) + `openAgentEventStream` (correlate `agent_input_id` → `turn_id`), `listAgentInteractions` / `resolveAgentInteraction` |
| `schedules/` (`defineSchedule`) | `omnara crons create --no-enabled` (or integration scheduled threads); enable only at cutover |
| `schedules/` (`defineDynamicSchedules`) | Keep policy-bearing/creator-authorized callbacks in the app backend; use `create_scheduled_message` only for agent self-reminders |
| `hooks/` | Keep blocking pre-turn/auth checks at launch/input or inside custom tools; map async observers to `POST /event-webhooks` |
| `instrumentation/` | Project `POST /otel-exporters` |

## 5. Provision resources & port code

Create prerequisites in order without mutating live resources unexpectedly:

1. **Secrets:** `npx omnara secrets create --owner-kind project --owner-project-id <project-id> --name <name> --material-kind generic --material-value "<val>" --json`. Before running `npx omnara secrets mcp-oauth` for OAuth MCP, check `npx omnara secrets list --owner-kind project --owner-project-id <project-id> --name <name> --json` (or use a fresh migration-specific name) because colliding names rotate the existing live OAuth secret. Never commit secret values.
2. **Skills:** Check each skill name against the exact collision key first with `npx omnara skills list --owner-kind project --owner-project-id <project-id> --name <skill-name> --json`—uploading an existing owner+name creates a new revision immediately used by attached live agents, so confirm before overwriting (or use a migration suffix). Upload with `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <skill-dir> --json`.
3. **Memory stores:** `npx omnara memory-stores create --name <name> --agent-access read_write --json` (+ `files upload` for seed files).
4. **Profiles (subagents first, then root):** Write `version: v1` YAML configs (omit default machine tools unless changing permissions; add `web_search`, `web_fetch`, `ask_question` explicitly if used). Check `npx omnara profiles list --name <name> --json` and confirm before updating an existing profile: `profiles create --name <name> --file <path> --json` or `profiles update <id> --file <path> --json`.
5. **Custom tools & callers:** Install `@omnara/sdk` (and `standardwebhooks` for webhooks). Configure `createOmnaraClient({ auth })` (set `baseUrl` only when self-hosting). Wrap `agent/tools/*.ts` in `createCustomToolWorker`, authorizing calls via the handler's `agentID`. For webhooks, save the signing secret and verify the unmodified raw body with `verifyEventWebhook({ body, headers, signingSecret })` before passing `payload.data` to `worker.handle()`, and run periodic paginated `worker.check()` recovery passes. Handle `CustomToolDeliveryError` for non-idempotent actions.
6. **Integrations & crons:** Wire `omnara integrations` and create crons disabled (`npx omnara crons create --no-enabled ...`) so they do not double-run alongside Eve before cutover.

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --activity-state idle --activity-state waiting_on_interaction --json
   ```
2. Check events (`npx omnara agents events list <agent-id> --json`) to confirm
   tools, approvals, and subagents work.
3. Share `<web-origin>/projects/<project-id>/agents/<agent-id>`, list created
   resources/files and cutover steps (such as enabling disabled crons), and note
   that original `agent/` files remain untouched.
