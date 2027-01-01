// Runs the host Worker in Node against stand-ins for D1 (node:sqlite) and R2
// (a Map):  node --test cloud/apps-host/test/
import { test, beforeEach } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { handle, resetKeyCache, Room } from "../src/worker.js";
import { fakeD1, fakeKV, testLogin } from "./fakes.mjs";

const login = testLogin();
const other = testLogin();
const jwk = login.jwk;
let nowSec = 1_800_000_000;
const token = (claims = {}, opts = {}) => login.token({ exp: nowSec + 3600, nbf: nowSec - 60, ...claims }, { key: opts.key ? opts.key : undefined, ...opts });

const ADMIN = "admin-token-for-agent-one-0123456789";
let env, fetches;

beforeEach(() => {
  resetKeyCache();
  nowSec = 1_800_000_000;
  fetches = 0;
  env = {
    DB: fakeD1(), FILES: fakeKV(), ACCESS_TEAM: "family", ACCESS_AUD: "app-tag",
    ADMIN_TOKENS: JSON.stringify({ one: ADMIN, two: "another-admin-token-0123456789abcdef" }),
    NOW: () => nowSec * 1000,
    FETCH_KEYS: async () => { fetches++; return { keys: [jwk] }; },
  };
});

const H = "https://apps.example.com";
const as = (email) => ({ "Cf-Access-Jwt-Assertion": token({ email }) });
const JSONCT = { "Content-Type": "application/json" };

async function call(method, path, headers = {}, body) {
  const r = await handle(new Request(H + path, { method, headers, body, redirect: "manual" }), env);
  const text = await r.text();
  let data = null;
  try { data = JSON.parse(text); } catch {}
  return { status: r.status, text, data, headers: r.headers };
}
const adm = (method, path, body, headers = {}) =>
  call(method, "/_admin/one" + path, { Authorization: "Bearer " + ADMIN,
    ...(body instanceof Uint8Array ? { "X-Content-Sha256": sha(body) } : body !== undefined ? JSONCT : {}), ...headers },
    body === undefined ? undefined : body instanceof Uint8Array ? body : JSON.stringify(body));
const sha = (bytes) => createHash("sha256").update(bytes).digest("hex");
const file = (s) => new TextEncoder().encode(s);

async function setup({ viewers = [] } = {}) {
  assert.equal((await adm("PUT", "/people", { "one@example.com": "one", "Two@Example.com": "two", "checks.access": "checks" })).status, 200);
  assert.equal((await adm("PUT", "/apps/hello", { viewers })).status, 200);
  assert.equal((await adm("PUT", "/apps/hello/files/index.html", file("<h1>hello home</h1>"))).status, 200);
  assert.equal((await adm("PUT", "/apps/hello/files/sub/index.html", file("sub index"))).status, 200);
  assert.equal((await adm("PUT", "/apps/hello/files/app.js", file("console.log(1)"))).status, 200);
}

test("pages: served only to a logged-in person on the list", async () => {
  await setup();
  let r = await call("GET", "/one/hello/", as("one@example.com"));
  assert.equal(r.status, 200);
  assert.match(r.text, /hello home/);
  assert.match(r.headers.get("Content-Type"), /text\/html/);
  assert.equal(r.headers.get("X-Content-Type-Options"), "nosniff");
  assert.equal(r.headers.get("X-Frame-Options"), "SAMEORIGIN");
  assert.equal(r.headers.get("Cross-Origin-Resource-Policy"), "same-origin");

  r = await call("GET", "/one/hello/");
  assert.equal(r.status, 401);
  assert.doesNotMatch(r.text, /hello home/);
  assert.equal((await call("GET", "/one/nothing/")).status, 401, "no login: an unknown app looks the same");
  assert.equal((await call("GET", "/one/hello/", as("stranger@example.com"))).status, 403);
  assert.equal((await call("GET", "/one/nothing/", as("one@example.com"))).status, 404);
  assert.equal((await call("GET", "/two/hello/", as("one@example.com"))).status, 403, "another agent's list is separate");

  r = await call("GET", "/one/hello?x=1", as("one@example.com"));
  assert.equal(r.status, 308);
  assert.equal(r.headers.get("Location"), "/one/hello/?x=1");
  assert.equal((await call("GET", "/one/hello/app.js", as("two@example.com"))).headers.get("Content-Type"), "text/javascript; charset=utf-8");
  assert.match((await call("GET", "/one/hello/sub/", as("one@example.com"))).text, /sub index/);
  assert.equal((await call("GET", "/one/hello/sub", as("one@example.com"))).status, 308);
  assert.equal((await call("POST", "/one/hello/index.html", as("one@example.com"), "x")).status, 405);

  const etag = (await call("GET", "/one/hello/", as("one@example.com"))).headers.get("ETag");
  assert.equal((await call("GET", "/one/hello/", { ...as("one@example.com"), "If-None-Match": etag })).status, 304);
});

test("pages: nothing outside the app's own files", async () => {
  await setup();
  await adm("PUT", "/apps/other", { viewers: ["two"] });
  await adm("PUT", "/apps/other/files/secret.txt", file("other app's file"));
  for (const p of ["/one/hello/missing.html", "/one/hello/.env", "/one/hello/..%2fother%2fsecret.txt",
    "/one/hello//index.html", "/one/hello/%00", "/one/hello/%zz", "/one/hello/sub/.hidden"]) {
    const r = await call("GET", p, as("one@example.com"));
    assert.equal(r.status, 404, p);
    assert.doesNotMatch(r.text, /other app/, p);
  }
  // A path that climbs is resolved before routing, so it is a request for
  // the other app and that app's own rule decides.
  for (const p of ["/one/hello/%2e%2e/other/secret.txt", "/one/hello/sub/%2e%2e/%2e%2e/other/secret.txt", "/one/hello/../other/secret.txt"]) {
    const r = await call("GET", p, as("one@example.com"));
    assert.equal(r.status, 403, p);
    assert.doesNotMatch(r.text, /other app/, p);
    assert.match((await call("GET", p, as("two@example.com"))).text, /other app/, p);
  }
  // The daemon cannot publish a dotfile or a path that climbs.
  for (const p of ["/apps/hello/files/.env", "/apps/hello/files/a/.git/config", "/apps/hello/files/..%2fx", "/apps/hello/files/a//b"]) {
    assert.equal((await adm("PUT", p, file("x"))).status, 400, p);
  }
});

test("viewers and stop", async () => {
  await setup({ viewers: ["one"] });
  assert.equal((await call("GET", "/one/hello/", as("one@example.com"))).status, 200);
  const r = await call("GET", "/one/hello/", as("two@example.com"));
  assert.equal(r.status, 403);
  assert.doesNotMatch(r.text, /hello home/);
  assert.equal((await call("GET", "/one/hello/_shell/whoami", as("two@example.com"))).status, 403);

  await adm("PUT", "/apps/hello", { viewers: [], wanted: "stopped" });
  assert.equal((await call("GET", "/one/hello/", as("two@example.com"))).status, 503);
  assert.equal((await call("POST", "/one/hello/_shell/event", { ...as("one@example.com"), ...JSONCT }, '{"kind":"x"}')).status, 503);
});

test("identity comes from the login, never from the request", async () => {
  await setup();
  let r = await call("GET", "/one/hello/_shell/whoami", { ...as("two@example.com"), "X-Shell-User": "one", "Cf-Access-Authenticated-User-Email": "one@example.com" });
  assert.deepEqual(r.data, { user: "two", app: "hello", agent: "one" });
  r = await call("GET", "/one/hello/_shell/whoami", { "Cf-Access-Jwt-Assertion": token({ email: undefined, common_name: "Checks.Access" }) });
  assert.equal(r.data.user, "checks", "a service token is a person only when the list names it");
  r = await call("PUT", "/one/hello/_shell/data/k", { ...as("two@example.com"), ...JSONCT }, '{"by":"one"}');
  assert.equal(r.data.by, "two");
});

test("login token: forged and stale tokens are refused", async () => {
  await setup();
  const get = (tok) => call("GET", "/one/hello/", tok === null ? {} : { "Cf-Access-Jwt-Assertion": tok });
  assert.equal((await get(token())).status, 200);
  assert.equal((await get(token({ aud: "app-tag" }))).status, 200, "aud as a plain string");
  const unsigned = token({}, { alg: "none" }).split(".").slice(0, 2).join(".") + ".";
  const cases = {
    "no token": null,
    "another application": token({ aud: ["other-tag"] }),
    expired: token({ exp: nowSec - 1 }),
    "no expiry": token({ exp: undefined }),
    "not valid yet": token({ nbf: nowSec + 3600 }),
    "another team": token({ iss: "https://evil.cloudflareaccess.com" }),
    "names nobody": token({ email: undefined }),
    "signed by another key": token({}, { key: other.privateKey }),
    "alg none": unsigned,
    "hmac alg": token({}, { alg: "HS256" }),
    malformed: "not-a-token",
  };
  for (const [name, tok] of Object.entries(cases)) assert.equal((await get(tok)).status, 401, name);

  // Unknown key ids must not make the host fetch keys on every request.
  const before = fetches;
  for (let i = 0; i < 5; i++) await get(token({}, { key: other.privateKey, kid: "k-unknown" }));
  assert.ok(fetches - before <= 1, `5 unknown key ids caused ${fetches - before} fetches`);

  // A failed fetch of the keys is retried soon, not after the whole gap.
  resetKeyCache();
  let broken = true;
  env.FETCH_KEYS = async () => { fetches++; if (broken) throw new Error("certs 503"); return { keys: [jwk] }; };
  assert.equal((await get(token())).status, 401);
  broken = false;
  assert.equal((await get(token())).status, 401, "not hammered straight away");
  nowSec += 6;
  assert.equal((await get(token())).status, 200, "works again seconds after the keys can be fetched");

  // Without the login settings the host serves nobody.
  env.ACCESS_AUD = "";
  assert.equal((await get(token())).status, 401);
});

test("another site cannot write", async () => {
  await setup();
  const post = (headers) => call("POST", "/one/hello/_shell/event", { ...as("one@example.com"), ...JSONCT, ...headers }, '{"kind":"tap"}');
  assert.equal((await post({ "Sec-Fetch-Site": "same-origin" })).status, 202);
  assert.equal((await post({ "Sec-Fetch-Site": "same-site" })).status, 403);
  assert.equal((await post({ "Sec-Fetch-Site": "cross-site" })).status, 403);
  assert.equal((await post({ Origin: H })).status, 202);
  assert.equal((await post({ Origin: "https://other.example.com" })).status, 403);
  assert.equal((await post({})).status, 202, "not a browser");
  assert.equal((await call("PUT", "/one/hello/_shell/data/k", { ...as("one@example.com"), ...JSONCT, "Sec-Fetch-Site": "same-site" }, "1")).status, 403);
  assert.equal((await call("DELETE", "/one/hello/_shell/data/k", { ...as("one@example.com"), "Sec-Fetch-Site": "cross-site" })).status, 403);
  assert.equal((await call("GET", "/one/hello/", { ...as("one@example.com"), "Sec-Fetch-Site": "cross-site" })).status, 200, "reads pass");
  const n = (await adm("GET", "/events")).data.events.length;
  assert.equal(n, 3, "only the three allowed posts were recorded");
});

test("shared data", async () => {
  await setup();
  const one = { ...as("one@example.com"), ...JSONCT }, two = { ...as("two@example.com"), ...JSONCT };
  assert.equal((await call("GET", "/one/hello/_shell/data/picks/day1", one)).status, 404);
  assert.equal((await call("PUT", "/one/hello/_shell/data/picks/day1", as("one@example.com"), '{"hotel":"A"}')).status, 415);
  assert.equal((await call("PUT", "/one/hello/_shell/data/picks/day1", one, "not json")).status, 400);
  assert.equal((await call("PUT", "/one/hello/_shell/data/bad%20key", one, "1")).status, 400);
  let r = await call("PUT", "/one/hello/_shell/data/picks/day1", one, '{"hotel":"A"}');
  assert.equal(r.status, 200);
  assert.deepEqual([r.data.value, r.data.by], [{ hotel: "A" }, "one"]);
  await call("PUT", "/one/hello/_shell/data/picks/day2", two, '"B"');
  await call("PUT", "/one/hello/_shell/data/Picks/x", one, "1");
  await call("PUT", "/one/hello/_shell/data/other", one, "1");
  r = await call("GET", "/one/hello/_shell/data?prefix=picks/", two);
  assert.deepEqual(r.data.items.map((i) => [i.key, i.by]), [["picks/day1", "one"], ["picks/day2", "two"]], "prefix is case-sensitive");
  assert.equal((await call("PUT", "/one/hello/_shell/data/big", one, '"' + "x".repeat(64 * 1024) + '"')).status, 413);
  assert.equal((await call("DELETE", "/one/hello/_shell/data/picks/day1", one)).status, 200);
  assert.equal((await call("GET", "/one/hello/_shell/data/picks/day1", one)).status, 404);

  // The agent reads and writes the same data from its side.
  r = await adm("GET", "/apps/hello/data?prefix=picks/");
  assert.deepEqual(r.data.items.map((i) => i.key), ["picks/day2"]);
  r = await adm("PUT", "/apps/hello/data/plan", { days: 3 });
  assert.equal(r.data.by, "agent");
  assert.deepEqual((await call("GET", "/one/hello/_shell/data/plan", one)).data.value, { days: 3 });
});

test("events: recorded with who did it, read and acknowledged by the daemon", async () => {
  await setup();
  const one = { ...as("one@example.com"), ...JSONCT };
  assert.equal((await call("POST", "/one/hello/_shell/event", one, '{"kind":"decide","text":"day 1: hotel A"}')).status, 202);
  assert.equal((await call("POST", "/one/hello/_shell/event", { ...as("two@example.com"), ...JSONCT }, '{"kind":"comment","text":"ok"}')).status, 202);
  assert.equal((await call("POST", "/one/hello/_shell/event", one, '{"kind":"Bad Kind"}')).status, 400);
  assert.equal((await call("POST", "/one/hello/_shell/event", one, JSON.stringify({ kind: "x", text: "y".repeat(2001) }))).status, 400);
  assert.equal((await call("POST", "/one/hello/_shell/event", one, JSON.stringify({ kind: "x", text: 5 }))).status, 400);

  let r = await adm("GET", "/events");
  assert.deepEqual(r.data.events.map((e) => [e.app, e.by, e.kind, e.text]), [["hello", "one", "decide", "day 1: hotel A"], ["hello", "two", "comment", "ok"]]);
  assert.match(r.data.events[0].uid, /^[0-9a-f-]{36}$/);
  assert.notEqual(r.data.events[0].uid, r.data.events[1].uid);
  const first = r.data.events[0].id;
  assert.equal((await adm("GET", "/events?after=" + first)).data.events.length, 1);
  assert.equal((await adm("POST", "/events/ack", { upto: first })).status, 200);
  assert.equal((await adm("GET", "/events")).data.events.length, 1, "an acknowledged event is gone; the rest stay");

  for (let i = 0; i < 199; i++) env.DB.raw.prepare("INSERT INTO app_events (uid, agent, app, by_user, kind, created_at) VALUES ('u' || random(),'one','hello','one','tap','t')").run();
  assert.equal((await call("POST", "/one/hello/_shell/event", one, '{"kind":"tap"}')).status, 429, "a flood is cut off");
});

test("admin side: needs the agent's own token", async () => {
  await setup();
  const bad = (headers) => call("GET", "/_admin/one/apps", headers);
  assert.equal((await bad({})).status, 401);
  assert.equal((await bad({ Authorization: "Bearer wrong" })).status, 401);
  assert.equal((await bad({ Authorization: "Bearer another-admin-token-0123456789abcdef" })).status, 401, "another agent's token");
  assert.equal((await bad(as("one@example.com"))).status, 401, "a family login is not an admin");
  assert.equal((await call("GET", "/_admin/nobody/apps", { Authorization: "Bearer " + ADMIN })).status, 401);
  env.ADMIN_TOKENS = JSON.stringify({ one: "short" });
  assert.equal((await call("GET", "/_admin/one/apps", { Authorization: "Bearer short" })).status, 401, "a weak token is never accepted");
});

test("admin side: files, listing and removal", async () => {
  await setup();
  let r = await adm("GET", "/apps/hello/files");
  assert.deepEqual(r.data.files.map((f) => f.path), ["app.js", "index.html", "sub/index.html"]);
  assert.equal(r.data.files[1].size, 19);
  assert.equal(r.data.files[1].sha, sha(file("<h1>hello home</h1>")));
  assert.equal((await call("PUT", "/_admin/one/apps/hello/files/x.txt", { Authorization: "Bearer " + ADMIN }, "x")).status, 400, "no hash");
  assert.equal((await adm("PUT", "/apps/hello/files/app.js", file("console.log(2)"))).status, 200);
  assert.equal((await call("GET", "/one/hello/app.js", as("one@example.com"))).text, "console.log(2)");
  assert.equal((await adm("DELETE", "/apps/hello/files/app.js")).status, 200);
  assert.equal((await call("GET", "/one/hello/app.js", as("one@example.com"))).status, 404);
  assert.equal((await adm("GET", "/apps/nothing/files")).status, 404);
  assert.equal((await adm("GET", "/apps")).data.apps[0].name, "hello");

  await call("PUT", "/one/hello/_shell/data/k", { ...as("one@example.com"), ...JSONCT }, "1");
  await call("POST", "/one/hello/_shell/event", { ...as("one@example.com"), ...JSONCT }, '{"kind":"x"}');
  assert.equal((await adm("DELETE", "/apps/hello")).status, 200);
  assert.equal((await call("GET", "/one/hello/", as("one@example.com"))).status, 404);
  assert.equal((await adm("GET", "/events")).data.events.length, 0);
  await adm("PUT", "/apps/hello", {});
  assert.equal((await adm("GET", "/apps/hello/data")).data.items.length, 0, "a new app of the same name does not inherit data");
});

test("files: the same bytes are stored once per agent, and dropped when unused", async () => {
  await setup();
  const lib = file("a shared library");
  const two = (method, path, body) => call(method, "/_admin/two" + path, { Authorization: "Bearer another-admin-token-0123456789abcdef",
    ...(body instanceof Uint8Array ? { "X-Content-Sha256": sha(body) } : JSONCT) }, body instanceof Uint8Array ? body : body && JSON.stringify(body));
  let puts = 0;
  const put = env.FILES.put;
  env.FILES.put = async (...a) => { puts++; return put(...a); };
  await adm("PUT", "/apps/other", {});
  for (const p of ["/apps/hello/files/lib.js", "/apps/other/files/lib.js", "/apps/other/files/copy.js"]) assert.equal((await adm("PUT", p, lib)).status, 200);
  assert.equal(puts, 1, "one write for three files");
  await two("PUT", "/apps/mine", {});
  assert.equal((await two("PUT", "/apps/mine/files/lib.js", lib)).status, 200);
  assert.equal(puts, 2, "another agent keeps its own copy");

  const size = env.FILES.map.size;
  const day = 25 * 3600;
  const get = (p) => call("GET", "/one/" + p, as("one@example.com"));
  // One app goes; the other still uses the bytes, however old they are.
  await adm("DELETE", "/apps/hello/files/lib.js");
  await adm("DELETE", "/apps/other/files/copy.js");
  nowSec += day;
  await adm("PUT", "/apps/hello/files/app.js", file("console.log(1)"));
  assert.equal(env.FILES.map.size, size);
  assert.equal(env.DB.raw.prepare("SELECT COUNT(*) n FROM blobs WHERE agent = 'one' AND sha = ?").get(sha(lib)).n, 1);
  // Unused, but uploaded less than a day ago: kept. After that: dropped.
  await adm("PUT", "/apps/other/files/lib.js", lib);
  await adm("DELETE", "/apps/other/files/lib.js");
  await adm("PUT", "/apps/hello/files/app.js", file("console.log(1)"));
  assert.equal(env.FILES.map.size, size);
  nowSec += day;
  await adm("PUT", "/apps/hello/files/app.js", file("console.log(1)"));
  assert.equal(env.FILES.map.size, size - 1);
  assert.ok([...env.FILES.map.keys()].some((k) => k.startsWith("two/_blob/" + sha(lib))), "the other agent's copy stays");
  // And it can come back.
  await adm("PUT", "/apps/hello/files/lib.js", lib);
  nowSec = Math.floor(Date.now() / 1000);
  assert.equal((await get("hello/lib.js")).text, "a shared library");
});

test("files: two uploads of the same bytes at once leave one copy", async () => {
  await setup();
  const size = env.FILES.map.size;
  const lib = file("both at once");
  const rs = await Promise.all(["a.js", "b.js"].map((p) => adm("PUT", "/apps/hello/files/" + p, lib)));
  assert.deepEqual(rs.map((r) => r.status), [200, 200]);
  assert.equal(env.FILES.map.size, size + 1);
});

test("files: published before blobs, still served, and moved on the next upload", async () => {
  await setup();
  const old = file("old layout");
  const key = `one/hello/old.js@${sha(old)}`;
  await env.FILES.put(key, old);
  env.DB.raw.prepare("INSERT INTO app_files VALUES ('one', 'hello', 'old.js', ?, ?, 'text/javascript')").run(sha(old), old.length);
  const get = () => call("GET", "/one/hello/old.js", as("one@example.com"));
  assert.equal((await get()).text, "old layout");
  assert.equal((await adm("PUT", "/apps/hello/files/old.js", old)).status, 200);
  assert.ok(!env.FILES.map.has(key), "the old copy is gone");
  assert.equal((await get()).text, "old layout");
  // A delete that fails, as on a spent daily limit, does not fail the upload.
  env.FILES.delete = async () => { throw new Error("429"); };
  const err = console.error; console.error = () => {};
  try { assert.equal((await adm("PUT", "/apps/hello/files/old.js", file("new"))).status, 200); } finally { console.error = err; }
  assert.equal((await get()).text, "new");
});

const WS = { Upgrade: "websocket", Origin: H };

test("rooms: only for a logged-in viewer, from the host's own pages", async () => {
  await setup({ viewers: ["one"] });
  const path = "/one/hello/_shell/room/abcd1234";
  assert.equal((await call("GET", path, { ...as("one@example.com"), ...WS })).status, 503, "not set up: the rest still works");
  const seen = [];
  env.ROOMS = { idFromName: (n) => n, get: (id) => ({ fetch: async (r) => { seen.push([id, r.url]); return new Response("in"); } }) };

  assert.equal((await call("GET", path, WS)).status, 401);
  assert.equal((await call("GET", path, { ...as("two@example.com"), ...WS })).status, 403, "not a viewer");
  assert.equal((await call("GET", path, { ...as("one@example.com"), ...WS, Origin: "https://evil.example.com" })).status, 403);
  assert.equal((await call("GET", path, { ...as("one@example.com"), Upgrade: "websocket" })).status, 403, "no Origin");
  assert.equal((await call("GET", path, { ...as("one@example.com"), Upgrade: "websocket", "Sec-Fetch-Site": "same-origin" })).status, 403, "Origin decides");
  assert.equal((await call("GET", path, as("one@example.com"))).status, 426);
  assert.equal((await call("GET", "/one/hello/_shell/room/short", { ...as("one@example.com"), ...WS })).status, 400);
  assert.equal((await call("GET", "/one/hello/_shell/room/abcd1234/x", { ...as("one@example.com"), ...WS })).status, 400);
  assert.deepEqual(seen, []);

  assert.equal((await call("GET", path + "?max=2&by=two", { ...as("one@example.com"), ...WS })).text, "in");
  await call("GET", path + "?max=99", { ...as("one@example.com"), ...WS });
  assert.deepEqual(seen, [["one/hello/abcd1234", "https://room/?by=one&max=2"], ["one/hello/abcd1234", "https://room/?by=one&max=8"]]);
});

test("rooms: messages reach the others, and the host says who is there", () => {
  const all = [];
  const r = new Room({ acceptWebSocket: (w) => all.push(w), getWebSockets: () => all });
  const sock = () => ({ readyState: 1, got: [], send(t) { this.got.push(t); }, close(c) { if (this.readyState === 1) { this.code = c; this.readyState = 3; } },
    serializeAttachment(a) { this.a = structuredClone(a); }, deserializeAttachment() { return this.a ?? null; } });
  const take = (w) => w.got.splice(0).map((t) => JSON.parse(t));
  const [a, b, c] = [sock(), sock(), sock()];
  r.enter(a, "one", 2);
  r.enter(b, "two", 2);
  assert.deepEqual(take(a).map((m) => m._room.people), [["one"], ["one", "two"]]);
  assert.deepEqual(take(b), [{ _room: { event: "join", by: "two", people: ["one", "two"] } }]);

  r.enter(c, "three", 2);
  assert.equal(c.code, 4001);
  r.webSocketMessage(c, '{"x":1}');
  r.webSocketClose(c);
  assert.deepEqual([a.got, b.got, c.got], [[], [], []], "a refused connection says and hears nothing");

  r.webSocketMessage(a, '{"x":1}');
  assert.deepEqual([take(a), take(b)], [[], [{ x: 1 }]]);
  r.webSocketMessage(a, '{"_room":{"event":"leave"}}');
  assert.deepEqual(take(b), [], "a page cannot speak as the host");

  b.readyState = 2;
  r.webSocketClose(b);
  r.webSocketError(b);
  assert.deepEqual(take(a), [{ _room: { event: "leave", by: "two", people: ["one"] } }], "told once");

  r.webSocketMessage(a, "x".repeat(16 * 1024 + 1));
  assert.equal(a.code, 1009);
  const d = sock();
  r.enter(d, "one", 2);
  for (let i = 0; i < 201; i++) r.webSocketMessage(d, "{}");
  assert.equal(d.code, 1008);
});
