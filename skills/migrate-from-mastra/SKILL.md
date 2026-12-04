---
name: migrate-from-mastra
description: Migrate a Mastra (@mastra/core) project to Omnara. Use when the user asks to migrate from Mastra to Omnara, port Mastra agents, tools, memory, workspaces, or MCP connections to Omnara, or run /migrate-from-mastra.
---

# Migrate from Mastra to Omnara

Port a [Mastra](https://mastra.ai) TypeScript project (`@mastra/*`) to Omnara:
move agent configs, durable loops, MCP connections, permissions, sandboxes, and
thread history onto Omnara while keeping business-logic tools and deterministic
workflows in your codebase. Leave original Mastra files intact until the user
confirms the migration works.

- If the Omnara MCP server is attached (`whoami`, `profiles_create`,
  `agents_launch`), use its tools instead of the CLI. Call `whoami` first; if
  unauthorized, ask the user to authorize the MCP server and retry before
  continuing.
- Otherwise use `npx omnara` (`--json` to parse IDs). Use
  `npx omnara <cmd> --help` or [docs.omnara.com](https://docs.omnara.com) on
  errors.

## 1. Choose target and connect to Omnara

First confirm whether the user is migrating to **Omnara Cloud** (default) or a
**self-hosted** deployment. If self-hosted, point the CLI at their origin before
logging in:

```sh
npx omnara config --api-url <origin>/api/v1 --issuer-url <origin>
```

Keep `<web-origin>` (`https://app.omnara.com` on Cloud, or `<origin>` when
self-hosted) and `<api-url>` (`https://api.omnara.com/v1` on Cloud, or
`<origin>/api/v1`) for SDK config and conversation links.

Run `npx omnara whoami`. If not logged in, start `npx omnara login` without
piping output, keep it running, and immediately send the user the printed URL
and code. Wait until `npx omnara whoami` succeeds.

Select the org and project (`npx omnara whoami --json`,
`npx omnara projects list --org <org-id> --json`; ask only if ambiguous), save
the selection, and list what is actually granted (do not assume
`omnara-openrouter` or `default-pool` exist on self-hosted instances):

```sh
npx omnara config --org <org-id> --project <project-id>
npx omnara grant models list --json
npx omnara grant pools list --json
```

## 2. Inventory the Mastra project

Search for `@mastra/*` imports and inspect:

- `new Mastra({ agents, workflows, tools, memory, workspace, mcpServers, observability })`
- `new Agent({ id, name, instructions, model, tools, agents, workflows, memory, workspace, inputProcessors, outputProcessors })`
- `createTool({ id, description, inputSchema, requireApproval, resumeSchema, execute })`
- `MCPClient` / `@mastra/connect` `tools()` (HTTP vs `stdio`, auth, `requireToolApproval`)
- `Memory` (thread/resource scoping, `lastMessages`, working/observational memory, semantic recall)
- `Workspace` (`LocalFilesystem`, `LocalSandbox`, tool permissions, skills)
- `AgentController` / supervisor `agents` / `forked` subagents
- `createWorkflow` (`.then()`, `.branch()`, `.parallel()`, `suspend()` / `resume()`)
- Call sites (`.generate()`, `.stream()`, `approveToolCall` / `declineToolCall`, routes, channels)

## 3. Confirm decisions

Summarize what you found and ask only unresolved choices in one message with
defaults, then wait for the reply:

1. **Models:** Map each Mastra `model` to a granted Omnara model (or add a BYO
   provider key).
2. **`createTool` execution:** Default to Omnara `type: custom` tools via
   `createCustomToolWorker` (`@omnara/sdk`); alternative is attaching an HTTP
   MCP server under `mcp:`.
3. **Memory, threads & semantic recall:**
   - `sdk.createAgent` starts an empty timeline. Confirm how to handle active
     Mastra threads at cutover (default: drain existing threads on Mastra and
     route new threads to Omnara, or seed a summary in `initial_input`).
   - Confirm whether working/observational memory is shared (Omnara memory
     store) or private per user/tenant (authorized custom tool or per-tenant
     store via derived `config_source`—a shared profile's `memory_stores:` is
     not partitioned by `actor`).
   - If using vector semantic recall, confirm keeping it as a custom/MCP tool or
     replacing with `storage_search` over memory store files.
4. **Workspaces:** Default to a granted sandbox pool (`default-pool` if listed)
   for `LocalSandbox` / `LocalFilesystem`, custom pool / BYO machine if needed,
   or omit `machine_sources`.
5. **Workflows:** Confirm keeping deterministic `createWorkflow` graphs in
   TypeScript while calling Omnara agents for LLM steps.

## 4. Mapping reference

| Mastra | Omnara |
| --- | --- |
| `new Agent(...)` | `agent.yaml` + profile (`aprf_…`) |
| `agent.generate()` / `agent.stream()` | `sdk.createAgent` (once per thread, persist `threadId -> agentID`) + `sdk.createAgentInput` (follow-ups with per-message `Idempotency-Key`) + `openAgentEventStream` (`stream_deltas: true`, auto `Last-Event-ID` resume; abort/break after turn `model_output` for per-request streaming) |
| `createTool(...)` | `tools.<name>: { type: custom, description, input_schema }` (convert Zod to JSON Schema) + `createCustomToolWorker`. Authorize every action from the handler's trusted `agentID`, never from a model-supplied ID alone. |
| `requireApproval: true` / `suspend()` | `permission.mode: always_ask` / built-in `ask_question`; resolve via `sdk.resolveAgentInteraction` (`Deny` accepts a reason string) |
| `MCPClient` (HTTP) / `@mastra/connect` | `mcp.<server>` (`a-z0-9-`, no underscores) + secret (`bearer`, `oauth`, `sigv4`); defaults to `always_ask`. `stdio` servers need an HTTP wrapper, custom tool, or machine CLI |
| `Memory` thread history | Durable agent timeline (`agt_…`) + auto compaction (`context_checkpoint`) |
| `Memory` `resourceId` | `actor: { provider_tenant_id, provider_user_id }` on inputs and interactions (attribution only, not access control) |
| Working / observational memory | `memory_stores:` for shared/project memory (`/memory/<store-name>/`); authorized custom tool or per-tenant `config_source` store for private per-user/per-tenant memory |
| Semantic recall (vector DB) | Custom tool or MCP server querying your vector DB |
| `Workspace` (`LocalFilesystem`, `LocalSandbox`) | `machine_sources` (granted pool, custom pool, or BYO `omnarad`) |
| Workspace skills | `omnara skills create` → `skills: [skl_…]` |
| Supervisor `agents` / `AgentController` `subagents` | `subagents.<key>: { type: profile, profile }` (or `type: self` for `forked: true`); peer messaging via `agents:` |
| Signals | `sdk.createAgentInput` with `delivery_mode: "steering"` (+ optional `cancel_open_interactions: true`) |
| `CostGuardProcessor` / processors | `omnara budgets`; keep custom input/output checks at your app boundary or tool handlers |
| `createWorkflow` | Keep deterministic orchestration in TypeScript; use `{ outcome: 'deferred' }` for long agent-invoked workflows |
| Observability / OTel | Project `POST /otel-exporters` + `traceparent` header |

## 5. Provision resources & rewrite code

1. **Secrets:** `npx omnara secrets create --owner-kind project --owner-project-id <project-id> --name <name> --material-kind generic --material-value "<val>" --json` (or `npx omnara secrets mcp-oauth`).
2. **Skills & memory stores:** Check `npx omnara skills list --json` before uploading so existing live skills are not silently overwritten, then run `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <dir> --json` and `npx omnara memory-stores create --name <name> --agent-access read_write --json`.
3. **Profiles (subagents first, then root):** Write `omnara/<agent-id>.yaml`, check `npx omnara profiles list --name <name> --json` (confirm before updating an existing profile), then `npx omnara profiles create --name <name> --file <path> --json` or `npx omnara profiles update <id> --file <path> --json`.
4. **Worker & callers:** Install `@omnara/sdk` (and `standardwebhooks` for webhooks). Configure `createOmnaraClient({ baseUrl: process.env.OMNARA_API_URL, auth })`. Wrap `createTool` handlers in `createCustomToolWorker`, authorizing calls via `agentID`. Verify webhooks on the unmodified raw body with `verifyEventWebhook({ body, headers, signingSecret })` before passing `payload.data` to `worker.handle()`, and run periodic paginated `worker.check()` recovery passes. Launch once per thread (`sdk.createAgent`), persist `threadId -> agentID`, send follow-ups with `sdk.createAgentInput`, stream with `openAgentEventStream` (narrowing on `'event_kind' in frame`, `'tool_call_id' in frame`, `'event' in frame`), and resolve approvals with `sdk.resolveAgentInteraction`.

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --json
   ```
2. Inspect `npx omnara agents events list <agent-id> --json` and
   `npx omnara agents interactions list <agent-id> --json`.
3. Share `<web-origin>/projects/<project-id>/agents/<agent-id>`, list created
   resources/files and remaining follow-ups, and note that original Mastra files
   remain untouched.
