# Design: apps an agent publishes for the family

Status: built on branch `agent-apps`, 2026-12-06. This replaces the first design of the same day, which served apps from the Mac through a tunnel (see History). Follows `docs/SPIKE-ARTIFACT-DECISION-PAGE.md`: Claude artifacts cannot be shared by an agent and have no default audience[^E1], so shell publishes the pages itself.

## 1. Intent

Apps the family just opens

## 2. Decisions

- **Apps are deployed to Cloudflare, not served from the Mac**: a tunnel is one more process to keep alive across agent and Mac restarts, and its pages go down with the Mac[^E2]. A deployed page stays up; only the agent's reaction waits for the Mac.
- **Static files plus built-in calls, with no server per app**: the one app agents host today is a file server plus an event log[^E3]. A server on Cloudflare would mean agent-written code in a restricted runtime and a deploy credential within an agent's reach. An app that needs its own server stays on `shell_pm` and `shell_tunnel`.
- **One host for every app, over a Worker per app**: agents publish by uploading files to a host that already runs, so they never hold a Cloudflare credential and nothing is deployed per app.
- **Live messages go through a Durable Object, over a direct browser link or a relay on the Mac**: two family devices on a two-player game failed to reach each other directly twice on 2026-12-28, and a relay on the Mac needs a public tunnel, which the first decision rules out. It fits the Workers Free plan: incoming WebSocket messages count 20 to 1 against 100,000 requests a day, and passing the limit fails instead of billing (developers.cloudflare.com/durable-objects/platform/pricing, read 2026-12-28).
- **The daemon asks for events, over the host calling the Mac**: asking is outbound only, so nothing on the Mac is exposed and a restart needs no repair. Cost: up to 20 seconds before the daemon hears of an event, which the 2-minute batching hides.
- **Who is viewing comes from the login token, never from the page**: today's app trusts a `by` field that any visitor can set, on a public link[^E3].
- **One hostname for all agents, apps at `/<agent>/<app>/`**: one DNS name, one certificate and one login application, set up once[^E4]. Cost: all apps share a browser origin, so one app's page could read another app's data, or post an event into it, as the same person, and the host must refuse cross-site writes and framing itself[^E5].

## 3. Components

- **AppDir**: one app's folder: manifest and static folder
- **AppTool**: MCP tool `shell_app`, which backs `POST /app`
- **Publisher**: uploads an AppDir's changed files to AppsHost
- **AppRegistry**: daemon's record of each app's folder and chat
- **AppsHost**: one Worker serving every app behind the login
- **PlatformAPI**: AppsHost's `_shell/` calls: viewer, shared data, events, rooms
- **Room**: a Durable Object that passes live messages between the people on a page
- **AdminAPI**: AppsHost's `/_admin/` calls for one agent's daemon
- **EventPoller**: fetches new events from AdminAPI, then acknowledges them
- **AppEvents**: turns a batch of events into one agent turn

## 4. Data flow

1. The agent writes an AppDir and calls AppTool with `deploy`.
2. Publisher checks the manifest and the static folder, and refuses a symlink or a missing `index.html` before anything is sent.
3. Publisher sends AdminAPI the list of people and the app's viewers, then uploads the files whose hash differs and deletes the ones that are gone[^E6]. A change that lets more people view is applied only after the files are up.
4. AppRegistry stores the app with the chat and real thread it came from. AppTool returns `https://apps.example.com/<agent>/<name>/`. The agent posts the link; it never changes.
5. A family member opens the link. The login asks for an emailed code, at most once a month, and passes the request on with a signed token[^E7].
6. AppsHost validates the token, maps the email to a person, and checks the app's viewers. It refuses a write that another site started[^E5]. Then it serves the file.
7. The page calls PlatformAPI to learn who is viewing, to read and write shared data, and to post an event.
8. EventPoller asks AdminAPI for events every 20 seconds, stores each one, and only then tells AdminAPI to drop them[^E8].
9. AppEvents waits for a quiet period and runs one turn in the app's chat and thread[^E9]. The agent replies there or answers `[noop]`.
10. The agent reads or changes shared data through AppTool, so a page can show content the agent updates without a redeploy.
11. The Mac is off. AppsHost keeps serving, and events wait there until EventPoller returns.

```mermaid
flowchart LR
  Agent([Agent]):::ext -->|writes| AppDir
  Agent -->|deploys| AppTool
  AppTool -->|runs| Publisher
  Publisher -->|reads| AppDir
  Publisher -->|uploads| AdminAPI
  AppTool -->|records| AppRegistry
  AppRegistry -->|stores| Apps[(apps)]
  Person([Family member]):::ext -->|logs in, opens| AppsHost
  AppsHost -->|serves| Files[(app_files)]
  AppsHost -->|hosts| PlatformAPI
  AppsHost -->|hosts| AdminAPI
  PlatformAPI -->|reads, writes| Data[(app_data)]
  PlatformAPI -->|appends| HostEvents[(host app_events)]
  EventPoller -->|fetches, acknowledges| AdminAPI
  EventPoller -->|stores| Events[(app_events)]
  AppEvents -->|batches| Events
  AppEvents -->|starts turn| Agent
  classDef ext fill:#eee,stroke:#888,color:#111;
```

## 5. Data model

| thing | why |
|---|---|
| Host `people` (agent, subject, person) | Who may open an agent's apps and what apps call them. Sent by the daemon from its config at each start and deploy, so the config stays the one place to edit |
| Host `apps` (agent, name, viewers, wanted) | What the host serves and to whom |
| Host `app_files` (agent, app, path, sha, size, ctype), bytes in a KV namespace, found through `blobs` (agent, sha, key, used_at) | The published copy. `sha` lets a redeploy skip unchanged files. The same bytes are stored once per agent, for all its apps, because the free plan allows 1000 KV writes a day; agents do not share, since the host does not check the hash. An upload also drops a few blobs no file has used for a day. Files published before `blobs` stay under a key per app until uploaded again. A key's bytes never change, so KV's delay in showing a changed value cannot serve old bytes as new. KV over R2: R2 has to be enabled on the account with a payment method |
| Host `app_data` (agent, app, key, value, by, updated_at) | Shared state. `by` is the validated person, or `agent` |
| Host `app_events` (id, uid, agent, app, by, kind, text) | Events not yet fetched. `uid` never repeats, even if the database is rebuilt |
| Daemon `apps` (name, dir, static, viewers, chat_id, thread_id (real), wanted) | Which folder owns a name and where its events are reported |
| Daemon `app_events` (uid unique, app, by, kind, text, chat_id, thread_id, delivered_at) | Kept until the turn that reports them is delivered. One row per `uid`, so a repeated fetch adds nothing |
| `apps` block in each agent's config under `~/.shell/` (hostname, admin_url, agent, admin_token, email → person) | Real identities and the token stay out of the repo |
| Host secret `ADMIN_TOKENS` (agent → token) and vars for the login team and application tag | One agent's token cannot touch another agent's apps. Without the tag the host serves nobody |

## 6. Interfaces

- **AppDir** `app.json`: `{"name", "static", "viewers"?}`. `name` is `[a-z0-9-]{1,32}`. `static` names a folder inside the AppDir, not the AppDir itself. `viewers` lists persons from the config; default: all of them. Refused, naming the cause: `backend`, an unknown field, a symlink, a file name outside letters, digits, spaces and `. _ - ( ) @ + , = ~`, no `index.html`, a file over 20 MB, more than 1000 files. Dotfiles are left out and counted. A file that changes or becomes a link between the check and its upload stops the deploy.
- **AppTool** `shell_app(action="deploy", dir)` returns the URL and counts of files uploaded, unchanged and removed. A second deploy of the same name from the same dir updates it and moves event reports to the calling chat, saying so; from a turn without a chat they stay where they were. Errors: apps not enabled (503); bad AppDir (400); name registered from another dir (409); a new app and no chat (400); AppsHost unreachable or refusing the token (502, worded as a setup problem for the owner); upload interrupted (the app stays registered and the answer says to deploy again). `list`; `stop`, `start` and `remove` take `name`; `data_list`, `data_get`, `data_put` and `data_delete` take `name` and `key`. `remove` deletes the published files, data and waiting events, and never touches local files.
- **AppsHost** `https://apps.example.com/<agent>/<name>/…`; `/<agent>/<name>` redirects to add the slash. No valid token: 401, the same for an unknown app. Person not on the agent's list, or not among the viewers: 403. Unknown app: 404. Stopped app: 503. A request that is not GET or HEAD is refused (403) unless it comes from the host's own pages (`Sec-Fetch-Site: same-origin`, or `Origin` equal to the host; a request with neither header is allowed)[^E5].
- **PlatformAPI** under `/<agent>/<name>/_shell/`: `GET whoami` → `{"user", "app", "agent"}`; `GET data?prefix=`, `GET data/<key>` (404 for a missing key is normal), `PUT data/<key>` (JSON, ≤ 64 KB, ≤ 2000 keys), `DELETE data/<key>`; `POST event {"kind", "text"}` → 202 (`kind` is `[a-z0-9_-]{1,32}`, `text` ≤ 2000 chars). JSON only (415). More than 200 events waiting: 429.
- **Room**: `GET room/<id>?max=<2-8>` as a WebSocket, under the same path. `id` is 8-64 of `[A-Za-z0-9_-]`, chosen by the page, and belongs to that one app. Each text message goes to everyone else in the room, in order, and nothing is stored. The host adds `{"_room": {"event": "join"|"leave", "by", "people"}}` when someone enters (the newcomer gets it too) or leaves; a page's own message starting with `{"_room"` is dropped. A full room closes with code 4001. A message over 16 KB (1009), more than 200 a second (1008) or a binary one (1003) closes that connection. The handshake needs an `Origin` equal to the host, since a browser lets any site open a WebSocket with the visitor's cookie. Stopping an app or removing a viewer does not close a connection that is already open. Host without the binding: 503.
- **AdminAPI** under `/_admin/<agent>/` with `Authorization: Bearer <token>`, reached at the host's `workers.dev` address, which has no login in front: `PUT people`; `GET apps`; `PUT`/`DELETE apps/<name>`; `GET apps/<name>/files`; `PUT`/`DELETE apps/<name>/files/<path>` (PUT carries `X-Content-Sha256`); `GET apps/<name>/data`, `GET`/`PUT`/`DELETE apps/<name>/data/<key>`; `GET events`; `POST events/ack {"upto"}`. Unknown agent or wrong token: 401, one answer for both. An answer that is not the host's JSON (a login page) is reported as a wrong `admin_url`.
- **AppEvents** sends `[App "<name>": N new events from its page … <person> <kind>: "<text>"]` with sender `app-event`. Event text is quoted as data. One turn per app per quiet period (2 min, at most 10 min after the first event; assumption), listing at most 30 events; the rest follow in the next turn. A busy session is waited out as for job exits[^E9]. If the turn cannot run at all, the chat gets its first line only and the events count as reported, as for job exits. A turn that runs while the daemon stops is reported again after the restart.

## 7. Plan

Owner only, before the first live deploy: `wrangler login`, the login application for the hostname, and the `apps` block in each agent's config (`docs/APPS-SETUP.md`).

1. **AppsHost**, **PlatformAPI**, **AdminAPI** [NEW] `cloud/apps-host/`: the Worker, its tables, and tests on Node.
2. **AppDir** [NEW] `internal/apps/manifest.go`: manifest and static-folder checks.
3. **Publisher** [NEW] `internal/apps/host.go`, `manager.go`: the AdminAPI client and the upload by hash.
4. **AppRegistry** [NEW] `internal/store/apps.go`.
5. **EventPoller** [NEW] `manager.go`, and **AppEvents** [NEW] `events.go`, which reuses the turn path of job exits[^E9].
6. **AppTool** [NEW] MCP tool, RPC route, and one prompt paragraph, offered only when the config is complete.
7. Deploy AppsHost to the owner's account and publish a hello page (live check, below).

Afterwards, not part of this build: the agent that owns today's trip app moves it onto this. Its server goes away; its pages switch to PlatformAPI[^E3].

## 8. Done

- The host serves only a logged-in person on the list, and refuses forged tokens and cross-site writes · proof: `node --test cloud/apps-host/test/worker.test.mjs` → `pass 10`, `fail 0`, including "login token: forged and stale tokens are refused" and "another site cannot write". Pages carry `X-Frame-Options: SAMEORIGIN` and `Cross-Origin-Resource-Policy: same-origin`.
- Deploy, viewers, stop, remove and the agent's data calls work against the host's own code · proof: `go test ./internal/apps ./internal/rpc -run 'TestApp' -v` → `--- PASS` for `TestAppDeployPublishes`, `TestAppDeployRefusals`, `TestAppDeployWidensViewersLast`, `TestAppDeployFileChangedMidway`, `TestAppViewersStopRemove`, `TestAppDataFromAgent`, `TestAppToolLifecycle`, `TestAppToolErrors`.
- No event is lost or reported twice · proof: same command → `--- PASS` for `TestAppEventsReachAgent`, `TestAppEventsOnceWhenAckFails`, `TestAppEventsSurviveRestart`, `TestAppEventsUnknownAppDoesNotBlock`, `TestAppEventsAllListed`, `TestAppEventsNotMarkedWhileStopping`.
- Live: a hello page deployed by `shell_app` opens on a second person's phone after the login while the daemon is stopped; a tap on it arrives as one turn after the daemon starts · proof: `curl` on the page URL with no login → not 200 and no page content; the chat shows the turn.

## Evidence

[^E1]: Why not artifacts · `docs/SPIKE-ARTIFACT-DECISION-PAGE.md`; code.claude.com/docs/en/artifacts and support.claude.com "Share artifacts", read 2026-12-06 · "Artifacts start private to you"; the headless tool has no share action; shared folders exist on Team and Enterprise plans but an artifact is moved into one by hand.
[^E2]: What the tunnel build cost · built and reviewed 2026-12-06, kept as `.worktrees/agent-apps-tunnel-build.patch` (not tracked) · it needed a tunnel service outside the daemon, a loopback listener and a process supervisor per agent. A fresh review found three blocking defects, all in the supervisor and tunnel parts: a backend slower than the health wait never came up, crash detection depended on child processes, and the tunnel refusal could be bypassed. Quick-tunnel links also change on restart: `../shell-tunnel/internal/tunnel/tunnel.go:86`; on the 2026-12-05 restart the trip app's link in the chat died.
[^E3]: What agents host today · one agent's trip-planning app, a 52-line `server.py`, read 2026-12-06 · a static file server plus `POST …/api/event` appending to a JSONL file and `GET …/api/state`; it accepts an event when its `by` field is one of two family labels, with no check of who sent it; exposed by a quick tunnel. Its pages load images from outside its own path, so it needs changes before it can move here.
[^E4]: Hostname and certificate · developers.cloudflare.com/ssl · "Universal SSL covers your apex domain and first-level subdomains", so one first-level name needs no paid certificate. The owner's domain already has its DNS on Cloudflare (`dig NS`, 2026-12-06).
[^E5]: Cross-site writes · reasoning, covered by the Worker test "another site cannot write" · every hostname under one registered domain is same-site, so the login cookie is sent with a request another of those sites starts, whatever its SameSite setting. Browsers send `Sec-Fetch-Site` and, on such a POST, `Origin`; the host refuses writes whose headers name another site.
[^E6]: The host's code runs in Cloudflare's local runtime · `wrangler dev --local` (wrangler 4.171.0) with `schema.sql` applied to its local D1, 2026-12-06 · `curl` to AdminAPI: people, app, file upload and listing, data put and list, events and ack, remove all returned the expected JSON; a page with no token, a malformed token, and a wrong admin token each returned 401. The page path with a real login token was not run there.
[^E7]: Login · developers.cloudflare.com, Validate JWTs, One-time PIN, Session management · the token arrives as the `Cf-Access-Jwt-Assertion` header; keys at `https://<team>.cloudflareaccess.com/cdn-cgi/access/certs`; check `aud` against the application's tag and `iss` against the team domain; the emailed code "expires 10 minutes after the initial request"; sessions "range from immediate timeout to one month". How many users the free plan includes was not found (assumption: two people fit).
[^E8]: Fetch, store, then acknowledge · `internal/apps/manager.go` `PollOnce`; `TestAppEventsOnceWhenAckFails` drops the first acknowledgement and sees the host keep the event and the agent hear of it once.
[^E9]: Turns nobody typed · `internal/daemon/daemon.go` (`syntheticTurn`), `internal/daemon/pmnotify.go` · job exits wait out a busy session, fall back to a plain line, and keep a pending row until delivered. AppEvents follows the same rules through `newAppEventDeliver`. No test asserts the sender string `app-event`; it is set in one place, `internal/daemon/apps.go`.

Not in this design: a server per app, versions and rollback of an app, public (no-login) apps, and isolation between apps.

Not verified yet:

- Free-plan limits of Workers, D1 and KV against this use (assumption: far below them at family scale, except KV's 1000 writes a day, which bounds how many new files can be uploaded: 577 were used by 13:23 PST on 2027-01-01, before files were shared between apps).
- The live path through the real login (Done, last item).
- Whether removing an app with hundreds of files stays within the Free plan's limits on a Worker (one storage call per file), and whether a 20 MB upload fits its CPU allowance.

Risks to settle with the owner:

- The apps hostname shares a registered domain with the owner's other sites, so an app's page could set cookies for that whole domain. A separate domain for apps removes this.
- An agent's token is in its config, which the agent can read. Whoever has it can publish under that agent's name, and nothing else.
- "Pass control" is read as: who may open an app, and whose action reaches the agent (assumption).

Review changes (2026-12-06, fresh-context review of this build): viewers widen only after the upload; a file is uploaded from the same bytes that were checked, without following a link; a turn lists 30 events and marks only those; events of a turn that ran during shutdown are reported again; an unreachable host answers 502; the login keys are fetched again seconds after a failed fetch; pages refuse framing by other sites; the tool server asks the daemon whether apps are on, with no change to its environment; deploy has a 15-minute limit, not one minute.

History: the first design (2026-12-06, morning) ran apps on the Mac behind a named tunnel with a per-agent gateway and backend supervisor. The owner chose deployment the same day, to stop depending on a tunnel across restarts. The manifest, the tool, viewers, the page-side calls and event batching carried over; the gateway, supervisor and tunnel runbook were dropped.
