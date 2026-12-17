---
name: migrate-from-openai-agents
description: Migrate an OpenAI Agents API (/v1/agents/sessions), OpenAI Agents SDK (openai-agents or @openai/agents), or Responses API agent project to Omnara. Use when the user asks to migrate from OpenAI Agents API/SDK to Omnara or run /migrate-from-openai-agents.
---

# Migrate from OpenAI Agents (API & SDK) to Omnara

Port an [OpenAI Agents API](https://developers.openai.com/api/docs/guides/agents-api/overview)
(`/v1/agents/sessions`), [OpenAI Agents SDK](https://developers.openai.com/api/docs/guides/agents/sdk)
(`openai-agents` Python or `@openai/agents` TypeScript), or Responses API agent
project to Omnara: move agent definitions, durable conversation state, approvals,
MCP servers, skills, and sandboxes onto Omnara while keeping business-logic tools
and guardrails in your codebase. Leave original files intact until the user
confirms the migration works.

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
`OMNARA_API_URL` to app processes. Keep `<api-url>` (to pass as SDK `baseUrl`
when self-hosting) and `<web-origin>` for conversation links.

Select the org and project (`npx omnara whoami --json`,
`npx omnara projects list --org <org-id> --json`; ask only if ambiguous), save
the selection, and list what is actually granted (do not assume
`omnara-openrouter` or `default-pool` exist on self-hosted instances):

```sh
npx omnara config --org <org-id> --project <project-id>
npx omnara grant models list --json
npx omnara grant pools list --json
```

## 2. Inventory the OpenAI Agents project

Search for OpenAI Agents API (`beta.agents`, `/v1/agents/sessions`, `OpenAI-Beta: agents=v1`, `codex exec-server`), Agents SDK (`openai-agents`, `@openai/agents`), and Responses API (`responses.create`, `previous_response_id`, `conversations`) usage and inspect:

- Saved agents & definitions (`beta.agents.create`, `Agent(...)`, `instructions` / dynamic instruction functions, `model`, `model_settings`, `reasoning`, `prompt_cache_options`, `text.format` / `output_type`)
- Function tools (`type: "function"` / `required_actions` / `agent.session.input.tool_result`, `@function_tool` / `tool(...)`, `needs_approval`, `is_enabled`, `review: "auto_review"`)
- Hosted & local built-in tools (`web_search`, `programmatic_tool_calling`, `tool_search` / `defer_loading`, `FileSearchTool`, `CodeInterpreterTool`, `ShellTool`, `ApplyPatchTool`, `computer_use` / `ComputerTool`, plugins / `capability_directories` / container `skills`)
- Environments & sandboxes (`environment.type: none | openai_hosted | self_hosted`, `environment_template_id`, `codex exec-server`, `SandboxAgent` / `Manifest`, `environment.files`, `/workspace/outputs` artifacts)
- Vaults & MCP connections (`vault_ids`, `static_bearer`, `mcp_oauth`, `environment_variable` / `domain_secrets`, `type: "mcp"` with `connection_origin: service | environment` or `stdio`, `HostedMCPTool`, `MCPServerStreamableHttp`, legacy `MCPServerSse`, `MCPServerStdio`, `allowed_tools` / filters, `require_approval`)
- Multi-agent orchestration (`multi_agent`, `agent.as_tool(...)` vs `handoffs` / `handoff(...)`, `input_filter`)
- Guardrails (`input_guardrails`, `output_guardrails`, `tool_guardrails`, `run_in_parallel`)
- State, memory, schedules & webhooks (`sessions`, `memory_stores`, `history_stores`, `automations`, `agent.session.*` webhooks, `SQLiteSession`, `MemorySession`, `conversation_id`, `previous_response_id`, `to_input_list()`, `RunContextWrapper`, `RunState` interruption resume)
- Call sites (`beta.agents.sessions.*`, `Runner.run`, `Runner.run_sync`, `Runner.run_streamed`, `run(...)`, `withTrace` / `trace()`, session budgets)

## 3. Confirm decisions

Summarize what you found and ask only unresolved choices in one message with
defaults, then wait for the reply:

1. **Models:** Use a granted Omnara model or connect the user's OpenAI API key
   via `npx omnara model-providers create --preset openai ...` + `models create`
   + `grant models add`.
2. **Function tools & runtime language:** Default to Omnara `type: custom` tools
   (served by `@omnara/sdk`'s `createCustomToolWorker` in TypeScript, or the
   REST tool-call/webhook endpoints in Python); alternative is a Streamable HTTP
   MCP server. Keep constrained `ApplyPatchTool` or restricted local `ShellTool`
   executors as custom tools rather than widening to unrestricted `run_command`.
3. **Orchestration (`as_tool` & `handoffs`):** Omnara `subagents:` run
   asynchronously (returning results via follow-up steering turns). Confirm
   whether `agent.as_tool()` can become async `subagents:` (`type: profile`) or
   needs synchronous app-side orchestration / `{ outcome: 'deferred' }` custom
   tools. For `handoffs`, default to app-side routing to a fresh isolated agent
   when per-customer isolation or `input_filter` applies.
4. **Sandboxes, vector search & sessions:** Default to a granted pool
   (`default-pool` if listed) only when full sandbox shell/code execution
   matches the source (`CodeInterpreterTool` / unrestricted `ShellTool`). If
   using `FileSearchTool`, confirm keeping vector search behind a custom/MCP
   tool or replacing shared docs with `memory_stores` + `storage_search`.
   Confirm draining active conversations at cutover or seeding a summary in the
   first `createAgentInput`.

## 4. Mapping reference

| OpenAI Agents (API & SDK) | Omnara |
| --- | --- |
| Saved agent (`/v1/agents`), `Agent(...)` | `agent.yaml` + profile (`aprf_…`). Put only trusted system rules in `instruction:`; never promote untrusted user/tenant text into `instruction:`. Map `prompt_cache_options.ttl` to `model.cache_retention` (`none` / `short` / `long`). |
| `sessions.create` / `events.create` / `events.stream`, `Runner.run()` / `run()` / `run_streamed()` | Verify `(conversationId, userId)` ownership, call `sdk.createAgent` once per conversation without `initial_input` (`Idempotency-Key` supported), persist `conversationId -> agentID` first, send every message via `sdk.createAgentInput` (`delivery_mode: queued \| steering`, `Idempotency-Key: msg:${messageId}`), capture `agent_input.id`, correlate the matching `agent_input` event on `openAgentEventStream` with a request deadline/signal to learn `turn_id` (resumes via `Last-Event-ID` / `after_sequence`; replay same-key submission if unadmitted to detect backlog cancellation), and render/stop only for that `turn_id` (exiting on `cancel_current`, terminal `stop_reason`, or a newer opening turn superseding `turn_id`). Map `input.cancel` to `POST /agents/{id}/cancel`, session deletion to `POST /agents/{id}/archive`, and partial session updates to `POST /agents/{id}/config`. |
| `type: "function"` (`required_actions` / `input.tool_result`), `@function_tool` / `tool(...)` | `tools.<name>: { type: custom, description, input_schema }` (JSON Schema from parameters/Pydantic/Zod) + `createCustomToolWorker` (or REST polling/webhooks). Authorize every action from the trusted `agentID`, never from a model-supplied ID alone. |
| `review: "auto_review" \| "none"`, `needs_approval` / `RunState` interruptions | `permission.mode: always_ask` (map callable predicates to `always_ask` or handler-side checks); list open approvals with `sdk.listAgentInteractions` (passing `include_subagents: true` when using subagents) and resolve each via `sdk.resolveAgentInteraction` against that interaction's `agent_id`. |
| `type: "mcp"` (`connection_origin: "service"`), `vault_ids` (`static_bearer`, `mcp_oauth`), `HostedMCPTool`, `MCPServerStreamableHttp` | `mcp.<server>` (`a-z0-9-`, no underscores; defaults to `always_ask`) + secret (`bearer`, `oauth`, `sigv4`, built-in OAuth flow). Translate `allowed_tools` / static MCP allowlists to `default_enabled: false` + explicit `tools.<name>.enabled: true` (dynamic filters need an authorized wrapper). |
| `type: "mcp"` (`stdio` / `connection_origin: "environment"`), `MCPServerStdio`, legacy `MCPServerSse` | Omnara's MCP client uses Streamable HTTP (`POST` JSON-RPC) and does not support legacy GET-SSE (`/sse`). Put `stdio`, environment-origin, and legacy GET-SSE servers behind a Streamable HTTP endpoint/adapter, convert to custom tools, or invoke via `run_command` on an attached machine. |
| `web_search` / `WebSearchTool` / `webSearchTool` | Explicit `web_search: {}` (+ `web_fetch: {}` if fetching pages) |
| `programmatic_tool_calling` | `code_mode: { enabled: true }` (commands invoke tools via `omnarad call <tool> '<json>'`) |
| `tool_search` + `defer_loading: true` | `deferred: true` on tools or MCP servers (implicitly enables `tool_search`) |
| `environment.type: "openai_hosted"` / templates, `CodeInterpreterTool`, unrestricted `ShellTool`, `SandboxAgent` | `machine_sources` with machine pool (`default-pool` or custom provider; auto-adds `run_command`, process/machine/storage tools). Flag that `secret_env_overlay` exposes env vars to sandbox processes (unlike egress-proxy vault `environment_variable` / `domain_secrets`); keep credentials off machines via worker-side MCP auth or backend custom tools. |
| `environment.type: "self_hosted"` (`codex exec-server`), `UnixLocalSandboxClient` | BYO machine (`omnara machines create-local` / `omnarad` daemon) referenced by `machine_name:` — eliminates per-session executor commands and `environment_connection` webhooks. |
| Constrained `ApplyPatchTool` / restricted local `ShellTool` | Keep as `type: custom` tools—do not widen to `machine_sources` / unrestricted `run_command` unless full shell authority matches the source. |
| Plugins (`.codex-plugin`, `.mcp.json`, `SKILL.md`), `capability_directories`, container `skills` | Move `.mcp.json` servers to `mcp:` and upload skill folders via `omnara skills create` → `skills: [skl_…]`. |
| `memory_stores` (`expected_revision`), `history_stores`, `FileSearchTool` | `memory_stores:` + `storage_*` (`expected_digest` for optimistic updates) for shared notes/docs. Omnara has no built-in cross-session `history_stores` tool—persist summaries in a memory store or back conversation/vector search with a custom/MCP tool (use custom tools or per-user/per-tenant `config_source` for private data). |
| `environment.files` & `/workspace/outputs` artifacts | Attach input files inline on `POST /inputs` (agent copies with `storage_download`); instruct the agent to publish output files from any machine (pool or BYO) with `storage_upload` to `/artifacts` and download via `GET /agents/{id}/artifacts/{artifactID}/content`. |
| `Sessions`, `conversation_id`, `previous_response_id` | Durable agent timeline (`agt_…`) + automatic compaction (`context_checkpoint`) |
| `multi_agent`, `agent.as_tool(...)` | Async background delegation via `subagents.<key>: { type: profile \| self, ... }` (completion reports arrive as steering inputs in a new turn; subagents support custom tools too). Use app-side orchestration or a `{ outcome: 'deferred' }` custom tool when the parent turn requires a synchronous return value. |
| `handoffs` (`input_filter`) | Default to app-side routing to a fresh isolated agent (passing only filtered input) whenever per-customer isolation or `input_filter` applies. Never use profile-level peer `agents:` (`agent_profile_ids`) in multi-tenant projects. Only allow explicit same-conversation peer `agent_ids`, or same-principal `POST /agents/{id}/config` when full history is allowed (never swap per-user secrets mid-conversation on a shared agent). |
| `input_guardrails` / `output_guardrails` / `tool_guardrails` | Run blocking `input_guardrails` before `createAgentInput` and `tool_guardrails` inside custom tool handlers. For blocking `output_guardrails`, buffer the turn instead of streaming raw `text_delta` frames to end users and validate the final `model_output` before display (note Omnara's timeline still records raw `model_output`). |
| `RunContextWrapper` / `context` | Persist `conversationId -> (userId, agentID)` in your app DB; authorize tools from `agentID`, and pass `actor` (requires an org API key, not a personal token) for attribution only. |
| `agent.text.format: json_schema` / `output_type` | Validate final `model_output` text against your schema, or define a custom tool whose `input_schema` captures the structured payload. |
| Automations (`/v1/agents/automations`) & `automations` tool | Cron triggers (`POST /cron-triggers` targeting `profile` or `agent`), one-time scheduled inputs (`scheduled_for`), and built-in scheduling tools (`create_scheduled_message`, `list_scheduled_messages`, `delete_scheduled_message`, `get_current_time`). |
| Session webhooks (`agent.session.*`) | Project/profile/agent `POST /event-webhooks` (Standard Webhooks verified with `verifyEventWebhook` / `zEventWebhookPayload`). |
| Tracing (`withTrace`, `trace()`, OTLP export) & session budgets | `GET /agents/{id}/turns/{turnID}/trace`, project `POST /otel-exporters` + `traceparent` header, and `POST /orgs/{orgID}/budgets`. |

## 5. Provision resources & port code

1. **Optional BYO OpenAI provider:** `npx omnara secrets create --owner-kind org --name openai-key --material-kind generic --material-value "<key>" --json`, `npx omnara model-providers create --name openai-prod --preset openai --credential-secret-id <sec-id> --json`, `npx omnara models create <mpc-id> --name <model> --provider-model-slug <slug> --context-window-tokens <tokens> --json`, `npx omnara grant models add --configured-model-id <mdl-id>`.
2. **Secrets, skills & memory stores:** Create project secrets with `omnara secrets create`. Before running `npx omnara secrets mcp-oauth`, check `npx omnara secrets list --owner-kind project --owner-project-id <project-id> --name <name> --json` (or use a fresh migration-specific name) because colliding names rotate the existing live OAuth secret. Before uploading any skill, check the exact collision key with `npx omnara skills list --owner-kind project --owner-project-id <project-id> --name <skill-name> --json` so existing live skills are not silently overwritten, then run `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <dir> --json`. Create any shared memory stores with `npx omnara memory-stores create --name <name> --agent-access read_write --json`.
3. **Profiles (subagents first, then root):** Write `omnara/<agent-name>.yaml` (`version: v1`), check `npx omnara profiles list --name <name> --json` (confirm before updating an existing profile), then `npx omnara profiles create --name <name> --file <path> --json` or `npx omnara profiles update <id> --file <path> --json`. Create any scheduled jobs disabled with `npx omnara crons create --no-enabled ...`.
4. **Workers & callers:** In TypeScript, install `@omnara/sdk` (and `standardwebhooks` for webhooks) and configure `createOmnaraClient({ auth })` (set `baseUrl` only when self-hosting)—use an org API key (not a personal CLI token) whenever backend callers supply external `actor` identities. Wrap function tools in `createCustomToolWorker`, authorizing calls via `agentID`, deduplicating side effects by `toolCallID`, verifying raw webhook bodies with `verifyEventWebhook`, and running periodic paginated `worker.check()` passes. In Python, call the same Bearer-authenticated REST endpoints (`/agents`, `/inputs`, `/events/stream`, `/tool-calls`, `/interactions`) and verify Standard Webhooks signatures before handling tool calls. Authorize `(conversationId, userId)` first, launch once per conversation without `initial_input`, persist `conversationId -> agentID`, send every message via `createAgentInput`, and correlate `agent_input.id` → `turn_id` on the event stream with a request deadline/signal (exiting on `cancel_current`, terminal `stop_reason`, or a newer opening turn superseding `turn_id`, and buffering instead of streaming raw `text_delta` when blocking `output_guardrails` apply).

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --activity-state idle --activity-state waiting_on_interaction --json
   ```
2. Inspect `npx omnara agents events list <agent-id> --json` and
   `npx omnara agents interactions list <agent-id> --json` to confirm tools,
   approvals, and subagents work.
3. Share `<web-origin>/projects/<project-id>/agents/<agent-id>`, list created
   resources/files and cutover steps, and note that original OpenAI Agents files
   remain untouched.
