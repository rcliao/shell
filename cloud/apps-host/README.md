# apps-host

The Cloudflare Worker that serves agent-published apps behind the family
login. Design: `docs/DESIGN-AGENT-APPS.md`. Owner setup: `docs/APPS-SETUP.md`.

| File | What it is |
|---|---|
| `src/worker.js` | The Worker: pages, the `_shell/` calls pages make, and the `/_admin/` calls a daemon makes |
| `schema.sql` | Its D1 tables; safe to apply again |
| `wrangler.example.toml` | Deploy config template; the real one lives in `~/.shell/app-host/` |
| `test/worker.test.mjs` | Tests, on Node with stand-ins for D1 and KV |
| `test/serve.mjs` | A local copy of the host, with no login, for trying an app and for the Go tests |

```bash
node --test cloud/apps-host/test/worker.test.mjs     # needs Node 22.5 or later
```

When `schema.sql` changed, apply it before deploying the Worker: a Worker that
looks for a missing table serves no pages.
