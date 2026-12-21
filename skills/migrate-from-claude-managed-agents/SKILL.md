---
name: migrate-from-claude-managed-agents
description: Migrate agents, environments, vaults, sessions, and client code from Claude Managed Agents to Omnara. Use when the user asks to migrate from Claude Managed Agents to Omnara or run /migrate-from-claude-managed-agents.
---

# Migrate from Claude Managed Agents to Omnara

Port a [Claude Managed Agents](https://platform.claude.com/docs/en/managed-agents/overview)
setup (Agents, Environments, Vaults, Skills, Memory stores, Sessions, and
event-streaming clients) to Omnara. Leave existing code and remote resources
intact until the user confirms the migration works.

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

## 2. Inventory Claude Managed Agents usage

Search the repo (and inspect remote definitions via `ant` if the user asks,
without printing secrets) for:

- `managed-agents-2026-04-01`, `/v1/agents`, `client.beta.agents`, `ant` agent `.md` files (`name`, `model`, `system`, `tools`, `mcp_servers`, `skills`, `multiagent`, permission policies)
- `/v1/environments`, `client.beta.environments` (cloud sandbox vs self-hosted worker, packages, network rules, repo/memory mounts)
- `/v1/vaults`, `client.beta.vaults` (`mcp_oauth`, `static_bearer`, `environment_variable`)
- `/v1/skills`, `client.beta.skills`
- `/v1/sessions`, `client.beta.sessions` (events, streaming, webhooks, scheduled deployments)

## 3. Confirm decisions

Summarize what you found and ask only unresolved choices in one message with
defaults, then wait for the reply:

1. **Model provider:** Use a granted model (e.g. `omnara-openrouter` on Cloud)
   or connect the user's own Anthropic/OpenAI/Bedrock key via
   `omnara model-providers create`.
2. **Environments:** Cloud environments → a granted sandbox pool (`default-pool`
   if listed) or a custom pool (E2B, Daytona, Modal, Blaxel, etc.). Self-hosted
   sandboxes → BYO machines running `omnarad`.
3. **Vault `environment_variable` secrets:** Flag that `secret_env_overlay`
   injects the real env var into machine processes (unlike Managed Agents'
   egress-proxy placeholder substitution). To keep credentials off machines
   entirely, use worker-side MCP auth (`mcp.<server>.auth.secret_id`) or backend
   custom tools. For GitHub access, `git_credentials` provides short-lived,
   repo-scoped on-machine Git auth (the App private key stays on the control
   plane, while `omnarad` serves the installation token to Git on the machine).
   Use `secret_env_overlay` only when sandbox CLIs need the env var directly.

## 4. Mapping reference

### Resources

| Claude Managed Agents | Omnara |
| --- | --- |
| Agent (`/v1/agents`) | `agent.yaml` (`acfg_…`) + profile (`aprf_…`) |
| Environment (cloud / self-hosted) | Machine pool (granted or custom) / BYO machine (`omnarad`) |
| Session (`/v1/sessions`) | Agent (`agt_…`) |
| Vault `static_bearer` / `environment_variable` | `generic` secret (`sec_…`) → `mcp.<name>.auth` (`bearer`) or `machine_sources[].secret_env_overlay` |
| Vault `mcp_oauth` | `oauth_token_set` secret via `omnara secrets mcp-oauth` → `mcp.<name>.auth` (`oauth`) (AWS SigV4 MCP uses `aws_credentials`) |
| Per-session `vault_ids` | Per-launch derived `config_source` referencing that user's secret IDs, or backend custom tools |
| `agent_toolset_20260401` | `machine_sources` (auto-adds `run_command`, process/machine/storage transfer tools) + explicit `web_search: {}`, `web_fetch: {}` |
| `mcp_servers` + `mcp_toolset` | `mcp.<name>` (`a-z0-9-`, no underscores; defaults to `always_ask`) |
| `tools: [{ type: "custom" }]` | `tools.<name>: { type: custom, description, input_schema }` + `createCustomToolWorker` (authorize calls via trusted `agentID`) |
| Skills (`/v1/skills`) | `omnara skills create` → `skills: [skl_…]` |
| Memory stores (`/mnt/memory/`) | `omnara memory-stores create` → `memory_stores:` (`/memory/<store-name>/`) for shared stores; per-tenant `config_source` or custom tools for private per-user memory |
| Multiagent (`predefined_agents` / `inline_agents`) | `subagents:` (`type: profile` / `type: self`) + `max_subagents`, `max_depth`, peer `agents:` |
| Scheduled deployments | `omnara crons create --no-enabled` (enable only at cutover; agents can self-remind via `create_scheduled_message`) |

### Events & control

| Claude Managed Agents | Omnara |
| --- | --- |
| `POST /v1/sessions` | `POST /orgs/{orgID}/projects/{projectID}/agents` |
| `user.message` | `POST /agents/{id}/inputs` (`delivery_mode: "queued" \| "steering"`) |
| `user.interrupt` | `POST /agents/{id}/cancel` (or steering with `cancel_open_interactions: true`) |
| `user.custom_tool_result` | `POST /agents/{id}/tool-calls/{toolCallID}/result` |
| `user.tool_confirmation` | `POST /agents/{id}/interactions/{interactionID}/resolve` (`[0]` Allow, `[1]` Deny) |
| `GET /v1/sessions/{id}/events/stream` | `GET /agents/{id}/events/stream?stream_deltas=true` / `openAgentEventStream` (resumes via `Last-Event-ID`, no manual history dedupe) |
| `agent.message` / deltas | `model_output` / `model_output_delta` |
| `agent.*_tool_use` / `agent.*_tool_result` | Tool calls on `model_output` + `tool_call_update` / `tool_result` |
| `agent.thread_context_compacted` | `context_checkpoint` |
| `session.status_idle` (`requires_action`) | `GET /agents/{id}` (`activity.state`), `GET /agents/{id}/interactions?state=open`, `GET /agents/{id}/tool-calls?state=ready&type=custom` (add `&include_subagents=true` for multiagent sessions, resolving against each item's `agent_id`) |
| Webhooks | Project `POST /event-webhooks` (verify raw body with `verifyEventWebhook`) |

## 5. Provision resources & rewrite code

1. **Optional BYO model provider:** `npx omnara secrets create --owner-kind org ...`, `npx omnara model-providers create --preset anthropic ...`, `npx omnara models create <mpc-id> --name <model> --provider-model-slug <slug> --context-window-tokens <tokens> --json`, `npx omnara grant models add --configured-model-id <mdl-id>`.
2. **Secrets, skills, memory stores, pools/machines:** Create with `omnara secrets create` / `secrets mcp-oauth` (before `secrets mcp-oauth`, check `npx omnara secrets list --owner-kind project --owner-project-id <project-id> --name <name> --json` or use a fresh name so colliding names do not rotate a live OAuth secret), `memory-stores create`, and (if needed) `pools create` + `grant pools add` or `machines create` + `grant machines add`. Before running `skills create`, check each skill name against the exact collision key with `npx omnara skills list --owner-kind project --owner-project-id <project-id> --name <skill-name> --json` so existing live skills are not silently overwritten.
3. **Profiles (subagents first, then parent):** Write `omnara/<name>.yaml` (`version: v1`), check `npx omnara profiles list --name <name> --json` (confirm before updating an existing profile), then `npx omnara profiles create --name <name> --file <path> --json` or `npx omnara profiles update <id> --file <path> --json`. Recreate schedules disabled with `npx omnara crons create --no-enabled ...`.
4. **Client code:** Replace `client.beta.*` (`anthropic-beta: managed-agents-2026-04-01`) with `@omnara/sdk` configured with `createOmnaraClient({ auth })` (set `baseUrl` only when self-hosting; or use Bearer-authenticated REST calls): `sdk.createAgent`, `sdk.createAgentInput`, `sdk.cancelAgent`, `openAgentEventStream` (narrowing on `'event_kind' in frame`, `'tool_call_id' in frame`, `'event' in frame`), `createCustomToolWorker` (verify webhooks with `verifyEventWebhook` + run periodic paginated `worker.check()` recovery passes + authorize via `agentID`), and `sdk.listAgentInteractions` (with `include_subagents: true` for multiagent sessions) / `sdk.resolveAgentInteraction` (targeting each interaction's `agent_id`).

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --activity-state idle --activity-state waiting_on_interaction --json
   ```
2. Check `npx omnara agents events list <agent-id> --json` to confirm tools,
   approvals, and streaming.
3. Share `<web-origin>/projects/<project-id>/agents/<agent-id>`, list created
   resources/files and cutover steps (such as enabling disabled crons), and note
   that existing Claude Managed Agents code/resources remain untouched.
