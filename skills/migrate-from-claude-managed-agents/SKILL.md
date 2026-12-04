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

1. **Model provider:** Use `omnara-openrouter` (default) or connect the user's
   own Anthropic/OpenAI/Bedrock key via `omnara model-providers create`.
2. **Environments:** Cloud environments → `default-pool` (default) or a custom
   sandbox pool (E2B, Daytona, Modal, Blaxel, etc.). Self-hosted sandboxes →
   BYO machines running `omnarad`.
3. **Vault `environment_variable` secrets:** Flag that `secret_env_overlay`
   injects the real env var into machine processes (unlike Managed Agents'
   egress-proxy placeholder substitution). Prefer `mcp.<server>.auth.secret_id`
   (stays on Omnara workers), custom tools (stays in user's backend), or
   `git_credentials` for GitHub; use `secret_env_overlay` only when sandbox
   CLIs need the env var directly.
4. **Target:** Omnara Cloud (default) or self-hosted Omnara.

## 4. Mapping reference

### Resources

| Claude Managed Agents | Omnara |
| --- | --- |
| Agent (`/v1/agents`) | `agent.yaml` (`acfg_…`) + profile (`aprf_…`) |
| Environment (cloud / self-hosted) | Machine pool (`default-pool` or custom) / BYO machine (`omnarad`) |
| Session (`/v1/sessions`) | Agent (`agt_…`) |
| Vault credentials (`static_bearer`, `mcp_oauth`, `environment_variable`) | Secrets (`sec_…`: `generic`, `oauth_token_set` via `secrets mcp-oauth`, `aws_credentials`) + grants. For per-user credentials, pass per-launch `config_source` or use custom tools |
| `agent_toolset_20260401` | `machine_sources` (auto-adds `run_command`, process/machine/storage transfer tools) + explicit `web_search: {}`, `web_fetch: {}` |
| `mcp_servers` + `mcp_toolset` | `mcp.<name>` (`a-z0-9-`, no underscores; defaults to `always_ask`) |
| `tools: [{ type: "custom" }]` | `tools.<name>: { type: custom, description, input_schema }` + `createCustomToolWorker` |
| Skills (`/v1/skills`) | `omnara skills create` → `skills: [skl_…]` |
| Memory stores (`/mnt/memory/`) | `omnara memory-stores create` → `memory_stores:` (`/memory/<store-name>/`) |
| Multiagent (`predefined_agents` / `inline_agents`) | `subagents:` (`type: profile` / `type: self`) + `max_subagents`, `max_depth`, peer `agents:` |
| Scheduled deployments | `omnara crons create` (+ built-in `create_scheduled_message`) |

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
| `session.status_idle` (`requires_action`) | `GET /agents/{id}` (`activity.state`), `GET /interactions?state=open`, `GET /tool-calls?state=ready&type=custom` |
| Webhooks | Project `POST /event-webhooks` (Standard Webhooks) |

## 5. Provision resources & rewrite code

1. **Optional BYO model provider:** `secrets create --owner-kind org`, `model-providers create --preset anthropic`, `models create`, `grant models create`.
2. **Secrets, skills, memory stores, pools/machines:** Create with `omnara secrets create` / `secrets mcp-oauth`, `skills create`, `memory-stores create`, and (if needed) `pools create` or `machines create` + `grant`.
3. **Profiles (subagents first, then parent):** Write `omnara/<name>.yaml` (`version: v1`), then `npx omnara profiles create --name <name> --file <path> --json` (or `profiles update <id>`). Recreate schedules with `omnara crons create`.
4. **Client code:** Replace `client.beta.*` (`anthropic-beta: managed-agents-2026-04-01`) with `@omnara/sdk` (or Bearer-authenticated REST calls): `sdk.createAgent`, `sdk.createAgentInput`, `sdk.cancelAgent`, `openAgentEventStream`, `createCustomToolWorker` (`handle` + periodic `check`), and `sdk.listAgentInteractions` / `sdk.resolveAgentInteraction` (pass `include_subagents: true` for multiagent).

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --json
   ```
2. Check `npx omnara agents events list <agent-id> --json` to confirm tools,
   approvals, and streaming.
3. Share `https://app.omnara.com/projects/<project-id>/agents/<agent-id>`, list
   created resources/files and manual follow-ups, and note that existing Claude
   Managed Agents code/resources remain untouched.
