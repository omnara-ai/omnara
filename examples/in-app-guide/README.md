# In-app guide

An agent that lives inside your web app and shows your users how to do things on the
page they are on. They ask a question; a cursor moves to the right control, highlights
it, and tells them what to do, one step at a time. It answers from your product's own
documentation, and it can also do the steps for them, asking approval before anything
that saves, sends, pays or deletes.

![The guide walking a user through inviting a teammate](../../docs/images/examples/in-app-guide.gif)

Unlike the other examples, this agent is for your customers, not your team. Every user
of your app gets their own agent profile on Omnara and their own conversation history,
and you can read every conversation step by step in the dashboard.

## Try the demo app

This folder is also a small app, Acme: a team workspace with members, projects and
settings, with the guide built in. Deploy it to see the guide working before you add it
to your own app.

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/omnara-ai/omnara/tree/main/examples/in-app-guide)
[![Deploy with Vercel](https://vercel.com/button)](https://vercel.com/new/clone?repository-url=https%3A%2F%2Fgithub.com%2Fomnara-ai%2Fomnara%2Ftree%2Fmain%2Fexamples%2Fin-app-guide&project-name=omnara-in-app-guide-demo&repository-name=omnara-in-app-guide-demo&env=OMNARA_API_KEY,OMNARA_ORG_ID,OMNARA_PROJECT_ID,GUIDE_SESSION_SECRET&envDescription=An%20Omnara%20API%20key%20with%20the%20developer%20role%20on%20a%20project%2C%20the%20org%20and%20project%20IDs%2C%20and%20a%20random%20session%20secret.&envLink=https%3A%2F%2Fgithub.com%2Fomnara-ai%2Fomnara%2Ftree%2Fmain%2Fexamples%2Fin-app-guide%23try-the-demo-app)

Both ask for these values:

| Variable | Value |
| --- | --- |
| `OMNARA_API_KEY` | An organization API token. In the Omnara dashboard, choose **All projects**, open **API Tokens**, create a token with the **Member** role, then grant it the **developer** role on the guide's project only. |
| `OMNARA_ORG_ID`, `OMNARA_PROJECT_ID` | The organization and project the guide's agents run in. |
| `GUIDE_SESSION_SECRET` | A random value, e.g. from `openssl rand -base64 32`. It signs visitor cookies and conversation tokens. |

The guide uses `anthropic/claude-sonnet-5.5` on `omnara-openrouter`, so grant that model
to the project, or set `GUIDE_MODEL_PROVIDER_CONFIG` and `GUIDE_MODEL` to one that is.
Set `GUIDE_SHOW_ONLY=true` to turn off "Do it for me".

There is no sign-in: each browser is an anonymous visitor with an ID in a signed cookie,
and gets its own agent profile ("Acme demo · Demo visitor · …") in your project. Anyone
with the URL can use the guide, and every conversation runs on your Omnara credits.
Acme's data lives in each visitor's browser, so nothing they change reaches anyone else.

To run it locally (Node 22+, pnpm):

```sh
cd examples/in-app-guide
pnpm install
cp .env.example .env   # fill in the values above
pnpm dev
```

Open the URL Vite prints and click **Ask Acme**. The app's own code is in [`app/`](app)
(the pages) and [`server/`](server): `app.ts` mounts `createGuideHandler` at
`/api/guide` and signs visitors in, and `agent-config.ts` is [agent.yaml](agent.yaml)
filled in for Acme, with its product notes written into the instruction.
[`worker.ts`](worker.ts) and [`api/index.ts`](api/index.ts) run that same server on
Cloudflare Workers and Vercel.

## What you need

- An Omnara account ([app.omnara.com](https://app.omnara.com)) and a project for the
  guide
- A web app you can add one component (or one script tag) and one server route to

## Add it to your app

Open Claude Code, Codex, Cursor, or any other coding agent in your app's repository and
say:

```text
Read https://raw.githubusercontent.com/omnara-ai/omnara/main/examples/in-app-guide/SKILL.md and follow it to add an in-app guide to this app.
```

Your coding agent follows [SKILL.md](SKILL.md). It reads your app first: how the front
end is built, how the server knows who is signed in, and where your product knowledge
is. It asks for the product name and whether the guide may act or only show. Then it
copies [`guide/`](guide) into your app, fills in [agent.yaml](agent.yaml), and checks
the guide on your app with you.

## How it works

Most examples are only an `agent.yaml`. This one also has [`guide/`](guide), because
part of it has to run inside your app: a widget in the browser and one route on your
server. Treat `guide/` as a reference implementation: you copy it into your app and own
that copy, and fixes made here don't reach it.

```
your app
  <Guide />  ── fetch + SSE ──▶  /api/guide/*  (createGuideHandler, server only)
   │ snapshot of the page                         │ Omnara API key, who the user is
   │ runs show_step / click / fill / submit       ▼
   └──────────── tool results ◀──── Omnara agent (one per conversation)
                                      ├─ four custom tools, answered by the browser
                                      └─ your product knowledge
```

1. The user asks a question. The widget sends it with a text snapshot of the page:
   headings, visible text, table rows, and every control with a short ref (`[e12]`).
   Your app adds no markup for this; the snapshot reads standard HTML and ARIA.
2. The agent works out the steps and calls one tool at a time. The tools are
   [custom tools](https://docs.omnara.com/tools/custom): Omnara holds each call until
   the widget in the user's browser runs it and posts the result, with a fresh
   snapshot.
   - **show_step** ("Show me"): move the cursor, highlight, and wait for the user.
   - **click** and **fill** ("Do it for me"): act for the user.
   - **submit**: the final save, send or pay. It is set to `always_ask`, so Omnara
     opens an approval that the panel shows before anything happens.
3. When the task is done, the agent replies with a short summary.

**One profile per user.** Your server creates an agent profile for each user the first
time they use the guide, with their name and role written into the instruction. Each
conversation is an agent launched from that profile, so the panel's history is that
user's agents and nothing else is stored.

**The key stays on your server.** The browser only talks to your route, with a session
token your server signed, so it can reach its own conversation and no one else's.

**What leaves the page.** Each snapshot goes to the model and is kept in the
conversation on Omnara: the page's visible text and the value of each field. Password,
card-number, security-code and one-time-code fields are sent without their value. For
anything else that shouldn't leave the page (a token shown once, a bank account, a
salary column), add `data-guide-private` to the field or to an element around it. The
guide still knows a control is there and can point at it, but sends none of the text,
names or values inside. Mark the smallest element that holds the secret, so the
buttons next to it keep their names.

**Product knowledge** comes from one of: a docs site's MCP server, a public docs site
read with `web_fetch`, or markdown files in a
[memory store](https://docs.omnara.com/agents/configuration#memory-stores). With
nothing written down, your coding agent writes short notes from your app's code and
screens and uploads those; read them before going live, because the guide repeats what
they say.

**Show only.** "Do it for me" is on by default. Pass `doMode: false` to
`createGuideHandler` and `showOnly` to the widget to turn it off: the route then leaves
the `click`, `fill` and `submit` tools out of the agent's config, so the agent can only
point, whatever it is asked. Start there if your app moves money or handles regulated
data.

## What it has been tested on

- Omnara's own dashboard (React, Radix dialogs and menus, a strict
  Content-Security-Policy): creating and revoking API keys, inviting members, adding
  secrets, creating projects, connecting Slack and a model provider, in both modes.
- Each knowledge source against that dashboard, with the same questions. With no
  source at all, walkthroughs still worked from the page, and concept questions got
  "I can't tell from this page" instead of a guess.
- One model, `anthropic/claude-sonnet-5.5`. The first highlight took 3 to 8 seconds
  and each later step about 3.

What it doesn't handle:

- Content inside iframes or drawn on a canvas, and custom code editors.
- The browser's own `confirm()` boxes: the user answers those; the guide can't see
  them.
- Very large pages: a snapshot lists the first 180 controls and 140 lines of text.
- Controls it can't name or see: an icon-only button with no label, or a clickable
  element with neither a role nor a pointer cursor. Give them a role and a name; that
  fixes the guide and your app's accessibility together.
- Component libraries other than Radix-style ones haven't been tried.
- "Do it for me" relies on the agent using `submit`, not `click`, for final actions.
  The instruction says so and Omnara then requires approval, but nothing on the page
  forces it. Use show only where that isn't good enough.
- More than one tab: only the tab the user last sent a message from runs steps. That
  uses the browser's Web Locks, which need https or localhost; on a plain http page
  every open tab runs them.
- A renamed user keeps their profile and history, and the agent is told the new name,
  but the profile keeps the name it was created with.
- Errors from Omnara: any 409 on a message (a full backlog, no credits) is treated
  like an ended conversation and starts a new one, and the user only sees "The guide
  is unavailable right now". Tell those cases apart to suit your app.
