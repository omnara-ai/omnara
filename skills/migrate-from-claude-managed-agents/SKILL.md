---
name: migrate-from-claude-managed-agents
description: Migrate agents, environments, vaults, sessions, and client code from Anthropic's Claude Managed Agents API to Omnara. Use when the user asks to migrate from Claude Managed Agents to Omnara or run /migrate-from-claude-managed-agents.
---

# Migrate from Claude Managed Agents to Omnara

Migrate an existing [Claude Managed Agents](https://platform.claude.com/docs/en/managed-agents/overview)
setup (Agents, Environments, Vaults, Skills, Memory stores, Sessions, and
event-streaming client code) to Omnara.

Keep existing Claude Managed Agents code and remote resources intact until the
user confirms the migrated Omnara setup works.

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

Check available models and machine pools:

```sh
npx omnara grant models list --json
npx omnara grant pools list --json
```

## 2. Inventory Claude Managed Agents usage

Search the repository (and, if the user has the `ant` CLI or `ANTHROPIC_API_KEY`
configured and asks you to inspect remote definitions, list them without
printing secrets) for Claude Managed Agents resources and SDK calls:

| Source pattern | What to inspect |
| --- | --- |
| `managed-agents-2026-04-01`, `/v1/agents`, `client.beta.agents`, `ant` agent `.md` frontmatter files | `name`, `model`, `system` prompt, `tools` (`agent_toolset_20260401`, `mcp_toolset`, `type: "custom"`), `mcp_servers`, `skills`, `multiagent` (`subagents`, `workflows`), permission policies |
| `/v1/environments`, `client.beta.environments` | Cloud sandbox packages/network rules vs self-hosted sandbox worker, mounted files/GitHub repos, memory store mounts (`/mnt/memory/`) |
| `/v1/vaults`, `client.beta.vaults` | `mcp_oauth` / `static_bearer` credentials (keyed by `mcp_server_url`) and `environment_variable` credentials (keyed by `secret_name`) |
| `/v1/skills`, `client.beta.skills` | Uploaded custom skills and skill folders |
| `/v1/sessions`, `client.beta.sessions` | Session creation (`agent`, `environment_id`, `vault_ids`, `resources`), event sending (`user.message`, `user.interrupt`, `user.custom_tool_result`, `user.tool_confirmation`, `system.message`), SSE streaming, webhooks, scheduled deployments |

## 3. Confirm migration decisions

Share a concise inventory and ask only what cannot be inferred, in one message
with clear defaults:

1. **Model provider:** Use `omnara-openrouter` (default, includes Claude models
   plus OpenAI/others) or connect the user's own Anthropic API key via
   `omnara model-providers create --preset anthropic` (or Bedrock/OpenAI/etc.).
2. **Environments / sandboxes:**
   - Cloud environments → `default-pool` (default) or a custom pool from any
     supported provider (E2B, Daytona, Modal, Blaxel, etc.) if custom packages
     or network allowlists are required.
   - Self-hosted sandboxes → BYO machines running `omnarad` (`omnara machines`)
     with outbound-only connections.
3. **Vault `environment_variable` secrets:** Call out an important security
   difference: Claude Managed Agents injects an opaque placeholder in the
   sandbox and substitutes the real secret at an egress proxy, whereas Omnara's
   `secret_env_overlay` injects the real environment variable into machine
   processes. Ask whether each credential should use:
   - An **MCP server** (`mcp.<server>.auth.secret_id`, stays on Omnara workers,
     never reaches the machine) or **custom tool** (stays in the user's
     backend) — recommended for sensitive credentials; or
   - `secret_env_overlay` on `machine_sources` — when a CLI in the sandbox needs
     the env var directly (for GitHub, prefer Omnara's `git_credentials`
     integration instead of a raw PAT).
4. **Deployment target:** Omnara Cloud (default) or self-hosted Omnara (same
   configs, CLI, and API).

Wait for the user's reply before creating resources or rewriting code.

## 4. Concept and API mapping

### Resource mapping

| Claude Managed Agents | Omnara | Notes |
| --- | --- | --- |
| **Agent** (`/v1/agents`) | **Agent Config** (`acfg_…`) + **Profile** (`aprf_…`) | Configs are immutable YAML/JSON documents; profiles provide a stable versioned name. Works with any model provider, not only Claude. |
| **Environment** (`/v1/environments`, cloud) | **Machine Pool** (`default-pool` or custom pool) | Referenced under `machine_sources: [{ machine_pool_name: ... }]`. |
| **Environment** (self-hosted sandbox worker) | **BYO Machine** (`omnarad`) | Outbound-only daemon; no custom bash/file worker code needed. Referenced by `machine_name`. |
| **Session** (`/v1/sessions`) | **Agent** (`agt_…`) | Launched from a `profile` or `config` via `POST /agents`. Durable history stored in Postgres. |
| **Vault** & **Credentials** (`/v1/vaults`) | **Secrets** (`sec_…`) + **Project Grants** | `static_bearer` → `generic` secret (`auth.type: bearer`); `mcp_oauth` → `oauth_token_set` (`omnara secrets mcp-oauth`); AWS → `aws_credentials` (`auth.type: sigv4`). |
| `agent_toolset_20260401` (`bash`, `read`, `write`, `edit`, `glob`, `grep`, `web_search`, `web_fetch`) | `machine_sources` + `web_search: {}` + `web_fetch: {}` | `machine_sources` automatically adds `run_command`, process tools (`read_process`, `write_process`, `watch_process`, `stop_process`, `list_processes`), machine tools, and `storage_upload`/`storage_download`. The agent reads/edits/searches machine files via `run_command`. Add `web_search` and `web_fetch` explicitly. |
| `mcp_servers` + `mcp_toolset` | `mcp:` map in `agent.yaml` | Single block per server (`url`, `auth`, `permission`, `default_enabled`, `deferred`, `tools`). Server names cannot contain underscores (`a-z0-9-`). MCP tools default to `always_ask`. |
| `tools: [{ type: "custom", ... }]` | `tools.<name>: { type: custom, description, input_schema }` | Handle via `@omnara/sdk` `createCustomToolWorker` or `GET /tool-calls?state=ready&type=custom` + `POST /tool-calls/{id}/result`. |
| **Skills** (`/v1/skills`) | **Skills** (`omnara skills create`, `skl_…`) | Attach under `skills:` in `agent.yaml`; loaded lazily via the `skill` tool. |
| **Memory stores** (`/mnt/memory/`) | **Memory stores** (`omnara memory-stores create`) | Attach under `memory_stores:`; accessed at `/memory/<store-name>/` via `storage_read`, `storage_write`, `storage_search`, `storage_list`, or copied to a machine with `storage_download`. |
| **Multiagent** (`subagents.predefined_agents` / `inline_agents`) | `subagents:` (`type: profile` / `type: self`) + `max_subagents`, `max_depth` | Create child profiles before parent profiles. Subagents share the parent's machines and report results back automatically. Peer messaging uses `agents:`. Dynamic workflows can be modeled with subagents or orchestration code. |
| **Scheduled deployments** | **Cron triggers** (`omnara crons create` / `POST /cron-triggers`) | Agents can also self-schedule with `create_scheduled_message`. |
| Session file / GitHub repo mounts | `git_credentials` (for GitHub repos), `memory_stores`, `initial_input` / `POST /inputs` file attachments, or custom pool startup scripts | Uploaded files are stored as Omnara [artifacts](/events/artifacts) (`/artifacts/<id>`). |

### Event and control mapping

| Claude Managed Agents | Omnara |
| --- | --- |
| `POST /v1/sessions` | `POST /orgs/{orgID}/projects/{projectID}/agents` (with `Idempotency-Key` and optional `message` or `initial_input`) |
| `POST /v1/sessions/{id}/events` (`user.message`) | `POST /agents/{id}/inputs` (`delivery_mode: "queued"` or `"steering"`) |
| `POST /v1/sessions/{id}/events` (`user.interrupt`) | `POST /agents/{id}/cancel` (or steering input with `cancel_open_interactions: true`) |
| `POST /v1/sessions/{id}/events` (`user.custom_tool_result`) | `POST /agents/{id}/tool-calls/{toolCallID}/result` (`outcome: "succeeded" \| "failed"`, `content_blocks`) |
| `POST /v1/sessions/{id}/events` (`user.tool_confirmation`) | `POST /agents/{id}/interactions/{interactionID}/resolve` (`answers: [{ option_indices: [0] }]` to Allow, `[1]` with optional `text` to Deny) |
| `GET /v1/sessions/{id}/events/stream` | `GET /agents/{id}/events/stream?stream_deltas=true` (or `@omnara/sdk` `openAgentEventStream`) |
| Reconnect: open stream + list full history + dedupe | Built-in `Last-Event-ID` (`after_sequence`) replay; `openAgentEventStream` reconnects and resumes automatically |
| `agent.message` / deltas | `model_output` / `model_output_delta` |
| `agent.custom_tool_use`, `agent.tool_use`, `agent.mcp_tool_use` | Tool calls inside `model_output` + live `tool_call_update` frames |
| `agent.tool_result`, `agent.mcp_tool_result` | `tool_result` |
| `agent.thread_context_compacted` | `context_checkpoint` |
| `session.status_idle` (`requires_action`) | `GET /agents/{id}` (`activity.state`: `running`, `waiting_on_interaction`, `idle`, `archived`), `GET /interactions?state=open`, `GET /tool-calls?state=ready&type=custom` |
| Webhooks (`session.status_idled`, etc.) | Project event webhooks (`POST /event-webhooks`, Standard Webhooks signature verification) |

## 5. Provision Omnara resources

Create resources in dependency order:

1. **Model provider** (only if using the user's own Anthropic/OpenAI/Bedrock key
   instead of `omnara-openrouter`):
   ```sh
   npx omnara secrets create --owner-kind org --name anthropic-api-key --material-kind generic --material-value "$ANTHROPIC_API_KEY" --json
   npx omnara model-providers create --name anthropic-prod --preset anthropic --credential-secret-id <sec-id> --json
   npx omnara models create --provider-config-id <mpc-id> --name <model-name> --provider-model-slug <slug> --json
   npx omnara grant models create --model-id <mdl-id> --json
   ```
2. **Secrets** (replacing Vault credentials):
   - Bearer tokens / env secrets:
     ```sh
     npx omnara secrets create \
       --owner-kind project \
       --owner-project-id <project-id> \
       --name <secret-name> \
       --material-kind generic \
       --material-value "<value>" \
       --json
     ```
   - MCP OAuth:
     ```sh
     npx omnara secrets mcp-oauth \
       --owner-kind project \
       --owner-project-id <project-id> \
       --name <secret-name> \
       --mcp-url <https://mcp.example.com/mcp> \
       --json
     ```
   - Note: Because Omnara secrets are referenced in `agent.yaml` (not passed as
     per-session `vault_ids`), if each end user needs their own MCP credentials,
     either derive a per-user `config_source` at launch pointing to that user's
     secret ID or execute user-authenticated actions via custom tools in your
     backend.
3. **Skills & memory stores:**
   - Upload each skill directory (`<name>/SKILL.md`) with
     `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <dir> --json`.
   - Create memory stores with
     `npx omnara memory-stores create --name <name> --agent-access read_write --json`
     and upload any seed files with `npx omnara memory-stores files upload`.
4. **Machine pools or BYO machines** (if `default-pool` is not enough):
   - Custom sandbox pool: `npx omnara pools create` + `npx omnara grant pools create`.
   - Self-hosted machine: `npx omnara machines create` + install `omnarad` + `npx omnara grant machines create`.
5. **Agent configs & profiles:**
   - Write YAML configs (e.g. `omnara/<agent-name>.yaml`) with `version: v1`.
   - Create subagent profiles first, then parent profiles referencing them under
     `subagents:`.
   - Create or update each profile:
     ```sh
     npx omnara profiles list --name <name> --json
     npx omnara profiles create --name <name> --file omnara/<agent-name>.yaml --json
     # or if it already exists:
     npx omnara profiles update <profile-id> --file omnara/<agent-name>.yaml --json
     ```
6. **Cron triggers** (if migrating scheduled deployments): create via
   `npx omnara crons create`.

## 6. Rewrite client code

1. Replace `@anthropic-ai/sdk` Managed Agents calls (`client.beta.agents`,
   `client.beta.environments`, `client.beta.sessions`, `client.beta.vaults`)
   with `@omnara/sdk` (for TypeScript/Node) or direct REST calls to
   `https://api.omnara.com/v1/orgs/{orgID}/projects/{projectID}/...` (for
   Python/Go/other languages — remove the `anthropic-beta: managed-agents-2026-04-01`
   header and use `Authorization: Bearer $OMNARA_TOKEN`).
2. **Launch & send inputs:**
   - Launch with `sdk.createAgent({ client, path: { orgID, projectID }, headers: { 'Idempotency-Key': ... }, body: { profile: profileID, name, initial_input } })`.
   - Send follow-ups with `sdk.createAgentInput` (`delivery_mode: 'queued'` or
     `'steering'`).
   - Stop a running turn with `sdk.cancelAgent`.
3. **Stream events:** Replace manual stream + history deduplication with
   `openAgentEventStream` (`query: { stream_deltas: true }`) or raw SSE with
   `Last-Event-ID`. Replace delta previews when `model_output` arrives.
4. **Custom tools & tool confirmations:**
   - Replace the `agent.custom_tool_use` → `user.custom_tool_result` loop with
     `createCustomToolWorker` (`worker.handle(update)` on `tool_call_update` +
     periodic `worker.check()`). Omnara enforces first-result-wins (`409`
     `tool_call_already_completed` on duplicates).
   - Replace `user.tool_confirmation` handling with
     `sdk.listAgentInteractions` (pass `include_subagents: true` when using
     multiagent) and `sdk.resolveAgentInteraction`. Reconcile open interactions
     on reconnect and periodically.

## 7. Verify the migration

1. Start any custom-tool worker if the agent declares `type: custom` tools.
2. Launch a test agent from the migrated profile:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   ```
3. Confirm tool calls, approvals, streaming, and (if configured) memory stores
   and subagents work end-to-end:
   ```sh
   npx omnara agents wait <agent-id> --json
   npx omnara agents events list <agent-id> --json
   ```
4. Print the conversation link
   `https://app.omnara.com/projects/<project-id>/agents/<agent-id>` and summarize:
   - Every Omnara resource created (profiles, secrets, skills, memory stores,
     pools/machines, crons).
   - Updated client/worker files in the repository.
   - Remaining manual follow-ups (e.g., completing MCP OAuth consent, rotating
     credentials, archiving old Claude Managed Agents sessions/vaults once
     verified).
