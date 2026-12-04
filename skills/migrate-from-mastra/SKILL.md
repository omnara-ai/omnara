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
3. **Memory & semantic recall:** Thread history moves to Omnara's agent
   timeline and working/observational memory to an Omnara memory store. If
   using vector semantic recall, confirm keeping it as a custom/MCP tool or
   replacing with `storage_search` over memory store files.
4. **Workspaces:** Default to `default-pool` if using `LocalSandbox` /
   `LocalFilesystem`, custom pool / BYO machine if needed, or omit
   `machine_sources`.
5. **Workflows:** Confirm keeping deterministic `createWorkflow` graphs in
   TypeScript while calling Omnara agents for LLM steps.

## 4. Mapping reference

| Mastra | Omnara |
| --- | --- |
| `new Agent(...)` | `agent.yaml` + profile (`aprf_…`) |
| `agent.generate()` / `agent.stream()` | `sdk.createAgent` + `sdk.createAgentInput` + `openAgentEventStream` (`stream_deltas: true`, auto `Last-Event-ID` resume) |
| `createTool(...)` | `tools.<name>: { type: custom, description, input_schema }` (convert Zod to JSON Schema) + `createCustomToolWorker` |
| `requireApproval: true` / `suspend()` | `permission.mode: always_ask` / built-in `ask_question`; resolve via `sdk.resolveAgentInteraction` (`Deny` accepts a reason string) |
| `MCPClient` (HTTP) / `@mastra/connect` | `mcp.<server>` (`a-z0-9-`, no underscores) + secret (`bearer`, `oauth`, `sigv4`); defaults to `always_ask`. `stdio` servers need an HTTP wrapper, custom tool, or machine CLI |
| `Memory` thread history | Durable agent timeline (`agt_…`, map `threadId -> agentId`) + auto compaction (`context_checkpoint`) |
| `Memory` `resourceId` | `actor: { provider_tenant_id, provider_user_id }` on inputs and interactions |
| Working / observational memory | `memory_stores:` (`/memory/<store-name>/` with `storage_read`/`write`/`search`/`list`) |
| Semantic recall (vector DB) | Custom tool or MCP server querying your vector DB |
| `Workspace` (`LocalFilesystem`, `LocalSandbox`) | `machine_sources` (`default-pool`, custom pool, or BYO `omnarad`) |
| Workspace skills | `omnara skills create` → `skills: [skl_…]` |
| Supervisor `agents` / `AgentController` `subagents` | `subagents.<key>: { type: profile, profile }` (or `type: self` for `forked: true`); peer messaging via `agents:` |
| Signals | `sdk.createAgentInput` with `delivery_mode: "steering"` (+ optional `cancel_open_interactions: true`) |
| `CostGuardProcessor` / processors | `omnara budgets`; keep custom input/output checks at your app boundary or tool handlers |
| `createWorkflow` | Keep deterministic orchestration in TypeScript; use `{ outcome: 'deferred' }` for long agent-invoked workflows |
| Observability / OTel | Project `POST /otel-exporters` + `traceparent` header |

## 5. Provision resources & rewrite code

1. **Secrets:** `npx omnara secrets create --owner-kind project --owner-project-id <project-id> --name <name> --material-kind generic --material-value "<val>" --json` (or `npx omnara secrets mcp-oauth`).
2. **Skills & memory stores:** `npx omnara skills create --owner-kind project --owner-project-id <project-id> --archive <dir> --json` and `npx omnara memory-stores create --name <name> --agent-access read_write --json`.
3. **Profiles (subagents first, then root):** Write `omnara/<agent-id>.yaml`, then `npx omnara profiles create --name <name> --file <path> --json` (or `profiles update <id>` if it exists).
4. **Worker & callers:** Install `@omnara/sdk`. Wrap `createTool` handlers in `createCustomToolWorker` driven by `tool_call_update` webhooks/SSE + periodic `worker.check()`. Replace `.generate()` / `.stream()` / `approveToolCall` with `sdk.createAgent` (with `Idempotency-Key` and `actor`), `sdk.createAgentInput`, `openAgentEventStream`, and `sdk.resolveAgentInteraction`.

## 6. Verify

1. Start the custom-tool worker (if created) and launch a test agent:
   ```sh
   npx omnara agents launch --profile <profile-id> --name "<name>-migration-test" --message "<test prompt>" --json
   npx omnara agents wait <agent-id> --json
   ```
2. Inspect `npx omnara agents events list <agent-id> --json` and
   `npx omnara agents interactions list <agent-id> --json`.
3. Share `https://app.omnara.com/projects/<project-id>/agents/<agent-id>`, list
   created resources/files and remaining follow-ups, and note that original
   Mastra files remain untouched.
