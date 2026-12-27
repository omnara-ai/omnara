# Personal agent over iOS RCS

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/omnara-ai/omnara/tree/main/examples/personal-agent)

A personal assistant you text from your iPhone. An Omnara agent with a sandbox machine, web tools, and scheduled messages talks to you over [Twilio RCS](https://www.twilio.com/docs/rcs). A small TypeScript receiver connects the two:

- **Agent → phone**: The agent calls the `send_user_message` [custom tool](https://docs.omnara.com/tools/custom) to send text, media, rich cards, carousels, and quick-reply buttons. Any `always_ask` permission prompts (or `ask_question` if enabled) also appear as RCS cards with tappable buttons.
- **Phone → agent**: Your replies, button taps, shared locations, and photos reach the agent as steering input. When Omnara accepts a message, an RCS typing indicator shows you it arrived.

The same Hono app in [app.ts](app.ts) runs on Cloudflare Workers and locally via [server.ts](server.ts). It uses only `fetch` and Web Crypto, with no Twilio SDK. It serves two routes:

| Route | Called by | Does |
| --- | --- | --- |
| `POST /webhook` | Omnara [event webhooks](https://docs.omnara.com/events/webhooks) | Verifies the Standard Webhooks signature. Runs `send_user_message` calls and presents open interactions as RCS. |
| `POST /twilio/inbound` | Twilio incoming-message webhook | Verifies `X-Twilio-Signature`. Accepts messages only from `USER_PHONE_NUMBER` and resolves question taps or steers the agent. |

The receiver serves exactly one agent (`OMNARA_AGENT_ID`). Webhooks for other agents are ignored, and recovery lists only that agent's ready `send_user_message` calls.

## What the agent can send

[agent.yaml](agent.yaml) defines `send_user_message` accepting `{ messages: [...] }` (1–5 messages sent sequentially in order so multi-part replies never arrive scrambled), and [rcs.ts](rcs.ts) validates every message against iOS RCS limits before calling Twilio. An invalid payload never reaches Twilio — the agent gets a failed result listing each problem, such as `messages[0].carousel.cards[1]: title and body together must be at most 160 characters (got 171)`, so it can fix the payload and retry.

| `kind` | Twilio request | Notes |
| --- | --- | --- |
| `text` | Messages API `Body` | With `actions`, a `twilio/card` chip list |
| `media` | Messages API `MediaUrl` (+ optional `Body`) | Image/video with `actions` becomes a `twilio/card`; non-image/video (PDFs, audio) with caption or `actions` auto-splits into bare media followed by a text/chip message |
| `card` | Content API `twilio/card` | Title (≤ 60 characters recommended), body, image/video media, `VERTICAL`/`HORIZONTAL` orientation, and thumbnail alignment |
| `carousel` | Content API `twilio/carousel` | 2–10 cards. Each card needs media, a body, and 1–2 actions, with `title + body` ≤ 160 characters and the same action-type order on every card |

Actions map to Twilio Content API buttons: `quick_reply` (title ≤ 20 characters), `url` (opens in Safari, `webview_size: NONE`), `phone_number` (E.164), `view_location`, `request_location`, and `calendar_event` (RFC 3339 times). Titles for every action except `quick_reply` can be up to 25 characters. A message can carry up to 11 actions as chips, with up to 4 buttons embedded in a card. Links in card descriptions aren't clickable on iOS, so the instruction tells the agent to put them in `url` buttons.

**Questions and permissions** are sent as a `twilio/card` with one `QUICK_REPLY` per option (up to 11) for single-question prompts. Each receiver-issued button uses `omnara:int:<interactionID>:q<question>:o<option>`, while model-authored `send_user_message` actions emit explicit `msg:` (replies/location requests) or `act:` (links/maps/calendar) payloads so they can never collide with receiver-issued buttons. Labels over 20 characters are shortened on the button and listed in full in the card body. The body also shows context, such as the command a permission prompt guards. If a permission prompt's details exceed RCS's 1,600-character limit, the **Allow** button is omitted and the card directs you to inspect and approve the full request in the Omnara console. A tap on a single-question prompt or permission button (**Allow** or **Deny**) resolves the interaction immediately. A tap on a non-permission question option that `allows_text` (such as "Other") asks you to reply with text instead. Multi-question prompts omit quick-reply buttons and list all questions in the card body so you can reply with text or answer in the Omnara console; late or retried taps on prompts that are no longer open are ignored so they never cancel a newer prompt.

**Everything else you send** becomes `steering` input with `cancel_open_interactions: true`, so a free-text reply replaces any open prompt. This matches Omnara's Slack and Discord integrations. Passive `ACTION` taps (opening a URL, map, or calendar button without sharing a location) are ignored so tapping a link never starts a turn or cancels an open approval. Each input uses `Idempotency-Key: twilio:<MessageSid>`, so a Twilio retry is never delivered twice. If Omnara rejects an inbound message (for example, an archived agent or full backlog) or retries are exhausted, the receiver sends you a brief RCS notice instead of silently dropping it. Photos, audio, PDFs, and documents you text are streamed from Twilio with a strict byte cap (authenticating only to `*.twilio.com` and following redirects without leaking credentials) and attached inline as Omnara `media` content blocks (up to 10 MiB per file / 24 MiB combined). iOS RCS link cards (rich link previews, `.url`/`.webloc`/plist link attachments, Apple Maps vCards, and `ChannelMetadata`/`InteractiveData` link cards) are extracted and forwarded as text notes alongside button payloads, shared locations, and unsupported attachment notes.

**Outbound sandbox media via R2**: `media_url` on `media`, `card`, and `carousel` messages accepts either a public `https://` URL or an Omnara artifact path (`/artifacts/art_...`, created via `storage_upload`). Twilio RCS accepts JPEG/PNG/GIF images, MP4/MPEG/WebM video, MP3/M4A/OGG audio, and PDFs up to 16 MB; unsupported formats (such as WebP, HEIC, MOV, or WAV) or oversized files are rejected before calling Twilio so the agent can convert or compress them in `/workspace` first. When `MEDIA_BUCKET` (Cloudflare R2) and `MEDIA_PUBLIC_BASE_URL` are configured, the worker fetches and validates artifact metadata first (deduplicating repeated artifact IDs and capping unique artifacts per call), streams each artifact directly into R2 with its content type and extension, and passes the public R2 HTTPS URL to Twilio.

## Deploy

### 1. Set up Twilio RCS

1. [Create an RCS sender](https://www.twilio.com/docs/rcs/onboarding) and wait for carrier approval. Until then, add your phone as a test device.
2. Set `TWILIO_RCS_SENDER_ID` (`rcs:my_agent`) for direct RCS delivery and typing indicators (SMS/MMS fallback is disabled; inbound messages must arrive over RCS).
3. On your RCS sender, set the incoming message webhook to `POST https://<your-host>/twilio/inbound`.

### 2. Set up Omnara

1. Run `openssl rand -base64 32` and save the value as a project-accessible **generic secret**.
2. Create a `read_write` memory store named `personal` in the project (for persistent notes under `/memory/personal/`), then create an agent profile from [agent.yaml](agent.yaml) and launch an agent from it. Change the model if `omnara-openrouter` / `google/gemini-4-neon` isn't granted to your project. The `default-pool` machine pool must exist. Omnara automatically attaches machine tools (`run_command`, processes, storage upload/download) and memory tools (`storage_read`, `storage_write`, `storage_list`, `storage_search`).
3. In the project's **Webhooks** tab, add `https://<your-host>/webhook`, scope it to that agent or its profile, subscribe to **Tool-call updates**, **Model output**, and **Tool results**, and select your signing secret. (**Tool-call updates** drives messaging and questions; **Model output** and **Tool results** keep the RCS typing indicator alive during longer turns and stop refreshing it when the agent ends its turn.)

### 3. Deploy the receiver

Use the button above, or `npx wrangler deploy` with these variables (`npx wrangler secret put <NAME>` for secrets):

| Variable | Description |
| --- | --- |
| `OMNARA_API_KEY` | Personal access token (`omnara_pat_v1_...`) or org API key. Inbound input is attributed to a `Twilio RCS` actor only with a non-PAT key, because Omnara rejects `actor` on user requests. |
| `OMNARA_ORG_ID`, `OMNARA_PROJECT_ID` | The agent's organization (`org_...`) and project (`proj_...`) |
| `OMNARA_AGENT_ID` | The agent to serve (`agt_...`) |
| `OMNARA_WEBHOOK_SIGNING_SECRET` | Base64 signing secret from step 2 (not the `sec_...` ID) |
| `TWILIO_ACCOUNT_SID`, `TWILIO_AUTH_TOKEN` | Twilio credentials. The auth token also verifies inbound signatures. |
| `TWILIO_RCS_SENDER_ID` | Your `rcs:...` sender ID. Used for RCS sends, typing indicators, and strict inbound `To` checks. |
| `USER_PHONE_NUMBER` | Your E.164 number. Non-RCS messages, messages to another sender, and messages from any other number get an empty TwiML reply. |
| `MEDIA_PUBLIC_BASE_URL` | Optional public `https://` base URL for the `MEDIA_BUCKET` R2 binding (e.g. your `r2.dev` URL or custom domain) to send `/artifacts/art_...` media over RCS |
| `PUBLIC_BASE_URL` | Optional public origin used for signature checks behind a proxy or tunnel |
| `OMNARA_API_URL` | Optional, defaults to `https://api.omnara.com/v1` |

Then text your RCS sender something like *"Remind me to stretch every weekday at 3pm"*.

## Typing indicators and read receipts

When Omnara accepts an inbound user message or question-button resolution (and never before), the receiver calls Twilio's RCS indicator API:

```http
POST https://messaging.twilio.com/v3/Indicators/Typing.json
{ "channel": "RCS", "from": "rcs:my_agent", "to": "rcs:+14155550123", "event": "START" }
```

On subsequent Omnara webhook events (`agent_input`, `model_output`, `tool_result`, `context_checkpoint`, and `tool_call_update`s that didn't just send a message or open a question), the receiver checks Omnara directly via `GET /agents/{agentID}` (`agent.activity.state`) rather than keeping local typing state. If the agent is still `running` (including during scheduled runs), it sends `Typing.json` again; once Omnara reports `idle`, `waiting_on_interaction`, or `archived`, it stops.

This call is best-effort. A failure is logged as a warning and doesn't fail the webhook, because Omnara has already accepted the input. It always uses `TWILIO_RCS_SENDER_ID`.

Twilio Programmable Messaging exposes `v3/Indicators/Typing.json` for RCS with `event: "START"` only — indicators auto-expire after 20 seconds or clear immediately when a reply is delivered, and Twilio has no separate `event: "END"` or standalone agent-to-user RCS read-receipt endpoint. (On WhatsApp, the same `Typing.json` call also marks the message read.)

## Run locally

Requires Node 22+ and pnpm:

```sh
cd examples/personal-agent
pnpm install --frozen-lockfile
cp .env.example .env   # fill in your values
pnpm start
```

Expose `http://127.0.0.1:3000` over HTTPS, for example with `cloudflared` or `ngrok`. Point Omnara at `/webhook` and Twilio at `/twilio/inbound`. Set `PUBLIC_BASE_URL` to the tunnel's origin so Twilio signatures verify against the URL Twilio actually called.

Run tests and type-checking:

```sh
pnpm test
pnpm run typecheck
```

## How delivery works

The Omnara webhook follows the same rules as [custom-tool-webhook](../custom-tool-webhook):

- **Success (`204`)**: The message was sent and the result submitted, or the question was presented.
- **Transient failure (`500`)**: Omnara redelivers with backoff for up to 10 minutes.
- **Permanent rejection (`400`, `413`, `422` from Omnara, or `400`/`422` payload rejections from Twilio when presenting an interaction)**: Logged and acknowledged with `204` so Omnara does not retry indefinitely. Auth, config, and timeout errors (`401`, `403`, `404`, `408`, `429`, `503`) still return `500` and retry through recovery.

`send_user_message` awaits every Twilio send in order before submitting the observed result (including accepted message SIDs, or partial-delivery details if a later message in a batch fails). When Twilio rejects a send, the agent gets a failed tool result that explains what was or wasn't delivered so it can adjust or retry.

A [recovery pass](https://docs.omnara.com/tools/custom#schedule-finite-recovery-checks) picks up any `send_user_message` calls still `ready` for this agent after redelivery stops. It runs at startup and every minute locally, and every minute from the Cloudflare Cron Trigger in [wrangler.jsonc](wrangler.jsonc). The worker itself is completely stateless — Omnara's API is the source of truth for tool-call state, open interactions, and agent activity, and delivery failures are handled with simple at-least-once retries rather than durable worker state.

Each rich message creates a Twilio Content template with generic placeholder variables, passing private text, approval context, coordinates, and calendar details via `ContentVariables` on `Messages.json` so private message text isn't stored in Content API templates. Media and button URLs (including paths and query strings) are stored literally in the template because Twilio requires sample URLs to resolve publicly, so keep them public and free of secret query tokens. Prune old `omnara_personal_agent_*` templates in the Twilio Console if you send a lot of them.

## Optional: self-configuration via Omnara MCP

By default, [agent.yaml](agent.yaml) does not grant Omnara admin tools. If you want your assistant to inspect or propose edits to its own config mid-conversation, add an allowlisted `mcp.omnara` block with `default_enabled: false` so admin tools like `agents_interactions_resolve`, `agents_launch`, `configs_create`, and destructive delete tools stay disabled:

1. Keep this agent in its own dedicated Omnara project.
2. In **All projects → Access → API Tokens**, create an **Org API key** (`omnara_org_v1_...`) with org role **`member`** and project role **`developer`** on **only** that project (`developer` grants `Manage project` without `Manage access`).
3. Save the token as a project-owned secret (`sec_...`) — pass it only to `mcp.omnara.auth.secret_id`, never into `machine_sources[].secret_env_overlay`.
4. Add this snippet to [agent.yaml](agent.yaml), replacing `{{OMNARA_MCP_URL}}` (for example `https://app.omnara.com/mcp` on Omnara Cloud, or your self-hosted MCP URL) and `{{OMNARA_API_KEY_SECRET_ID}}`:

```yaml
mcp:
  omnara:
    url: "{{OMNARA_MCP_URL}}"
    auth:
      type: bearer
      secret_id: "{{OMNARA_API_KEY_SECRET_ID}}"
    deferred: true
    default_enabled: false
    permission:
      mode: always_allow
    tools:
      orgs_list: { enabled: true }
      projects_list: { enabled: true }
      agents_list: { enabled: true }
      agents_get: { enabled: true }
      configs_get: { enabled: true }
      profiles_list: { enabled: true }
      profiles_get: { enabled: true }
      grant_models_list: { enabled: true }
      tools_catalog: { enabled: true }
      agents_update:
        enabled: true
        permission:
          mode: always_ask
      profiles_update:
        enabled: true
        permission:
          mode: always_ask
```

Because `agents_update` and `profiles_update` use `permission.mode: always_ask`, self-edits require approval before taking effect (large config diffs over 1,600 characters omit the phone **Allow** button and direct you to approve in the Omnara console).
