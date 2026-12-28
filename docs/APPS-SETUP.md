# Agent-hosted apps: owner setup

What the owner does once so that agents can publish apps with `shell_app`
(design: `docs/DESIGN-AGENT-APPS.md`). Agents never hold a Cloudflare
credential; these steps are the only ones that do.

Names used below: the domain `example.com`, the apps hostname
`apps.example.com`, the agents `one` and `two`. Real values go in
`~/.shell/`, never in this repository.

## What you end up with

| Thing | Where | Who uses it |
|---|---|---|
| The apps host, a Worker | your Cloudflare account | everyone |
| `apps.example.com` | DNS and certificate, made by the deploy | the family, after the login |
| `apps-host.<subdomain>.workers.dev` | made by the deploy | the daemons, with their tokens |
| A login application for `apps.example.com` | Cloudflare Zero Trust | the family |
| A D1 database and a KV namespace | your Cloudflare account | the host |
| `~/.shell/app-host/wrangler.toml` | this machine | you, to deploy |
| An `apps` block in each agent's config | `~/.shell/agents/<agent>/` | the daemon |

## 1. Log in and create the storage

```bash
npx wrangler login
npx wrangler d1 create apps-host              # prints database_id
npx wrangler kv namespace create apps-host-files   # prints id
```

## 2. Write the deploy config

```bash
mkdir -p ~/.shell/app-host
cp cloud/apps-host/wrangler.example.toml ~/.shell/app-host/wrangler.toml
```

Fill in `main` (the absolute path of `cloud/apps-host/src/worker.js`), the
hostname under `routes`, `database_id` and the KV `id`. Leave `ACCESS_AUD` empty for now:
while it is empty the host serves nobody.

## 3. Create the tables, the tokens, and deploy

```bash
C=~/.shell/app-host/wrangler.toml
npx wrangler d1 execute apps-host --remote --file cloud/apps-host/schema.sql --config $C

# One token per agent. Keep them: each goes into that agent's config in step 5.
openssl rand -hex 24      # for agent one
openssl rand -hex 24      # for agent two
npx wrangler secret put ADMIN_TOKENS --config $C
#   paste:  {"one": "<token one>", "two": "<token two>"}

npx wrangler deploy --config $C     # prints the workers.dev address
```

## 4. Put the login in front of the hostname

In the Cloudflare dashboard, Zero Trust → Access → Applications → Add an
application → Self-hosted:

- **Application domain:** `apps.example.com`
- **Session duration:** 1 month
- **Identity providers:** One-time PIN (a code sent by email)
- **Policy:** action Allow, include Emails: each family member's address

Copy the application's **Application Audience (AUD) tag**, and note your team
name (the part before `.cloudflareaccess.com`). Put both under `[vars]` in
`~/.shell/app-host/wrangler.toml` and deploy again.

Do not add the `workers.dev` address to the application: the daemons reach
the host through it.

## 5. Tell each agent

In `~/.shell/agents/<agent>/config.json`:

```json
"apps": {
  "enabled": true,
  "hostname": "apps.example.com",
  "admin_url": "https://apps-host.<subdomain>.workers.dev",
  "agent": "one",
  "admin_token": "<token one>",
  "people": { "one@example.com": "one", "two@example.com": "two" }
}
```

`people` maps a login email to the name apps see. An email that is allowed by
the login policy but is not in this map gets a 403 from the host. Then
`./shell multi restart`.

## 6. Check

```bash
T='<token one>'; A=https://apps-host.<subdomain>.workers.dev
curl -s -H "Authorization: Bearer $T" $A/_admin/one/apps     # {"apps":[…]} — JSON, not a login page
curl -s -o /dev/null -w '%{http_code}\n' $A/one/anything/     # 401: no page without a login
curl -s -o /dev/null -w '%{http_code}\n' https://apps.example.com/one/anything/   # 302 or 401/403: the login
```

Then ask an agent to deploy a page and open its link on a phone.

## Adding rooms to a host that is already running

Rooms (`_shell/room/<id>`, live messages between people on a page) need a
Durable Object. Copy the `[[durable_objects.bindings]]` and `[[migrations]]`
blocks from `cloud/apps-host/wrangler.example.toml` into
`~/.shell/app-host/wrangler.toml`, check that `main` points at a checkout that
has them, and deploy again:

```bash
npx wrangler deploy --config ~/.shell/app-host/wrangler.toml
```

Published apps, their data and the login are not touched. Until this is done,
rooms answer 503 and everything else works.

## Trying an app without Cloudflare

```bash
ADMIN_TOKENS='{"one":"0123456789abcdef0123456789abcdef"}' node cloud/apps-host/test/serve.mjs 8787
```

runs the same host code on this machine with no login (and no rooms): open
`http://127.0.0.1:8787/one/<app>/?as=one@example.com`. Point a test agent at
it with `"admin_url": "http://127.0.0.1:8787"`. Never expose that port.

## When something is wrong

| What you see | Likely cause |
|---|---|
| The tool says "an answer that is not the host's" | `admin_url` is the hostname with the login in front. Use the `workers.dev` address |
| The tool says the host answered 401 | The agent's `admin_token` or `agent` does not match the `ADMIN_TOKENS` secret |
| The page says "Not logged in" after a login | `ACCESS_TEAM` or `ACCESS_AUD` is wrong, or the login application does not cover the hostname |
| The page says "not on the family list" | The email is not in the agent's `people`, or the daemon has not restarted since it was added |
| A page event never reaches the chat | The daemon is down or cannot reach the host; `grep "apps:" <daemon log>` |

## Known limits

- Apps are static files. An app that needs its own server stays on
  `shell_pm` and `shell_tunnel`, with a public link.
- All apps of all agents share one browser origin, so one app's page could
  read another app's data, or post an event into it, as the same person. Publish only pages the agents
  wrote.
- Whoever holds an agent's token can publish under that agent's name. It
  lives in the agent's config, which the agent can read.
