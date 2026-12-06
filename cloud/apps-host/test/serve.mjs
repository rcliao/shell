// A local copy of the apps host for trying an app without Cloudflare, and
// for the daemon's tests:
//
//   ADMIN_TOKENS='{"one":"<token>"}' node cloud/apps-host/test/serve.mjs [port]
//
// It prints "listening <port>". There is no login page here: a request names
// its viewer with ?as=<email> once (kept in a cookie) or an X-Dev-User
// header, and the server signs the login token the Worker checks. Never
// expose this server: anyone who reaches it can be anyone.
import { createServer } from "node:http";
import { handle } from "../src/worker.js";
import { fakeD1, fakeKV, testLogin } from "./fakes.mjs";

const login = testLogin();
const env = {
  DB: fakeD1(), FILES: fakeKV(), ACCESS_TEAM: "family", ACCESS_AUD: "app-tag",
  ADMIN_TOKENS: process.env.ADMIN_TOKENS || "{}",
  FETCH_KEYS: async () => ({ keys: [login.jwk] }),
};

const server = createServer(async (req, res) => {
  const chunks = [];
  for await (const c of req) chunks.push(c);
  const url = new URL(req.url, `http://${req.headers.host}`);
  const headers = new Headers();
  for (const [k, v] of Object.entries(req.headers)) {
    if (k.toLowerCase() === "cf-access-jwt-assertion") continue;
    headers.set(k, Array.isArray(v) ? v.join(", ") : v);
  }
  const cookie = /(?:^|;\s*)dev_user=([^;]+)/.exec(req.headers.cookie || "");
  const as = url.searchParams.get("as") || req.headers["x-dev-user"] || (cookie && decodeURIComponent(cookie[1]));
  if (as && !url.pathname.startsWith("/_admin/")) headers.set("Cf-Access-Jwt-Assertion", login.token({ email: as }));
  const body = chunks.length && req.method !== "GET" && req.method !== "HEAD" ? Buffer.concat(chunks) : undefined;
  const r = await handle(new Request(url, { method: req.method, headers, body }), env);
  const out = {};
  r.headers.forEach((v, k) => { out[k] = v; });
  if (url.searchParams.get("as")) out["Set-Cookie"] = `dev_user=${encodeURIComponent(as)}; Path=/; HttpOnly; SameSite=Lax`;
  res.writeHead(r.status, out);
  res.end(Buffer.from(await r.arrayBuffer()));
});

server.listen(Number(process.argv[2] || 0), "127.0.0.1", () => console.log("listening " + server.address().port));
