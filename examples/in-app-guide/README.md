# In-app guide

An Omnara agent embedded inside your web app that walks users through tasks on the live page. Users ask a question, and an on-screen cursor highlights each control one step at a time—or performs the steps for them, asking approval before anything that saves, sends, pays, or deletes.

![The guide walking a user through inviting a teammate](../../docs/images/examples/in-app-guide.gif)

## Add it to your app

Point Claude Code, Codex, Cursor, or another coding agent at [SKILL.md](SKILL.md) from your app's repository:

```text
Read https://raw.githubusercontent.com/omnara-ai/omnara/main/examples/in-app-guide/SKILL.md and follow it to add an in-app guide to this app.
```

The skill inspects your frontend, auth, and docs, copies [`guide/`](guide) into your app, configures [agent.yaml](agent.yaml), wires one `/api/guide/*` server route plus `<Guide />` (or a `<script>` tag for non-React apps), and verifies it with you.

## Try the demo

This folder is also a standalone workspace demo (**Acme**) with the guide built in so you can try it before integrating it into your own app.

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/omnara-ai/omnara/tree/main/examples/in-app-guide)
[![Deploy with Vercel](https://vercel.com/button)](https://vercel.com/new/clone?repository-url=https%3A%2F%2Fgithub.com%2Fomnara-ai%2Fomnara%2Ftree%2Fmain%2Fexamples%2Fin-app-guide&project-name=omnara-in-app-guide-demo&repository-name=omnara-in-app-guide-demo&env=OMNARA_API_KEY,OMNARA_ORG_ID,OMNARA_PROJECT_ID,GUIDE_SESSION_SECRET&envDescription=An%20Omnara%20API%20key%20with%20the%20developer%20role%20on%20a%20project%2C%20the%20org%20and%20project%20IDs%2C%20and%20a%20random%20session%20secret.&envLink=https%3A%2F%2Fgithub.com%2Fomnara-ai%2Fomnara%2Ftree%2Fmain%2Fexamples%2Fin-app-guide%23try-the-demo)

| Variable | Description |
| --- | --- |
| `OMNARA_API_KEY` | Organization API token (**Member** org role, granted **developer** on the guide's project only) |
| `OMNARA_ORG_ID`, `OMNARA_PROJECT_ID` | Organization and project where guide agents run |
| `GUIDE_SESSION_SECRET` | Random secret (`openssl rand -base64 32`) used to sign visitor cookies and session tokens |

Optional overrides: `GUIDE_MODEL_PROVIDER_CONFIG` and `GUIDE_MODEL` (defaults to `omnara-openrouter` / `anthropic/claude-sonnet-5.5`, which must be granted to the project), `GUIDE_SHOW_ONLY=true` (disables "Do it for me"), and `OMNARA_API_URL`.

> **Note:** The demo has no sign-in—each browser gets an anonymous cookie-backed profile in your project, workspace state stays in `localStorage`, and conversations use your Omnara credits.

To run the demo locally (Node 22.12+, pnpm):

```sh
cd examples/in-app-guide
pnpm install
cp .env.example .env   # fill in the values above
pnpm dev
```

Open the URL Vite prints and click **Ask Acme**.

## How it works

```
your app
  <Guide />  ── fetch + SSE ──▶  /api/guide/*  (createGuideHandler, server only)
   │ page snapshot                                │ Omnara API key + current user
   │ runs show_step / click / fill / submit       ▼
   └──────────── tool results ◀──── Omnara agent (one per conversation)
                                      ├─ custom tools executed by the browser
                                      └─ your product knowledge
```

- **Browser custom tools**: Each message sends a text snapshot of visible text and interactive controls (`[e12]`) from standard HTML/ARIA. The agent calls [custom tools](https://docs.omnara.com/tools/custom) one at a time: `show_step` points and waits for the user, while `click`, `fill`, and `submit` (`always_ask` approval) drive "Do it for me". Pass `doMode: false` to `createGuideHandler` and `showOnly` to `<Guide />` to restrict it to guidance only.
- **Per-user profiles & server-side auth**: Each user gets their own Omnara agent profile and conversation history. Your API key stays on the server; the browser authenticates only with a server-signed session token.
- **Privacy**: Password, card, and OTP field values are automatically redacted. Add `data-guide-private` to any element containing sensitive values (tokens, salaries, account numbers) so the guide can still point at it without sending its contents.
- **Product knowledge**: Configured in [agent.yaml](agent.yaml) from a docs MCP server, a public docs site via `web_fetch`, or markdown files in an Omnara [memory store](https://docs.omnara.com/agents/configuration#memory-stores).

## What it has been tested on

- Omnara's own dashboard (React, Radix dialogs and menus, a strict Content-Security-Policy): creating and revoking API keys, inviting members, adding secrets, creating projects, connecting Slack and a model provider, in both modes.
- Each knowledge source against that dashboard, with the same questions. With no source at all, walkthroughs still worked from the page, and concept questions got "I can't tell from this page" instead of a guess.
- One model, `anthropic/claude-sonnet-5.5`. The first highlight took 3 to 8 seconds and each later step about 3.

## Limitations

- Content inside iframes or drawn on a `<canvas>`, and custom code editors.
- The browser's own `confirm()` boxes: the user answers those; the guide can't see them.
- Very large pages: a snapshot lists the first 180 controls and 140 lines of text.
- Controls it can't name or see: an icon-only button with no label, or a clickable element with neither a role nor a pointer cursor. Give them a role and a name (`aria-label`); that fixes the guide and your app's accessibility together.
- Component libraries other than Radix-style ones haven't been tried.
- "Do it for me" relies on the agent using `submit`, not `click`, for final actions. The instruction says so and Omnara then requires approval, but nothing on the page forces it. Use `showOnly` where that isn't good enough, such as when the app moves money or handles regulated data.
- More than one tab: only the tab the user last sent a message from runs steps. That uses the browser's Web Locks, which need HTTPS or localhost; on a plain HTTP page every open tab runs them.
- A renamed user keeps their profile and history, and the agent is told the new name, but the profile keeps the name it was created with.
- Errors from Omnara: any 409 on a message (a full backlog, no credits) is treated like an ended conversation and starts a new one, and the user only sees "The guide is unavailable right now". Tell those cases apart to suit your app.
- [`guide/`](guide) is a reference implementation you copy and own; fixes made here don't reach your copy.
