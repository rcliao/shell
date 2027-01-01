// The apps host: one Worker that serves every agent's apps behind the family
// login (docs/DESIGN-AGENT-APPS.md).
//
//   /<agent>/<app>/…            pages, for a logged-in family member
//   /<agent>/<app>/_shell/…     platform calls from those pages
//   /_admin/<agent>/…           the agent's daemon, with its bearer token
//
// Who is viewing comes only from the validated login token. Nothing a page
// or a request header says is trusted.

const NAME_RE = /^[a-z0-9][a-z0-9-]{0,31}$/;
const KEY_RE = /^[A-Za-z0-9._:/-]{1,200}$/;
const KIND_RE = /^[a-z0-9_-]{1,32}$/;
const ROOM_RE = /^[A-Za-z0-9_-]{8,64}$/;
const PATH_RE = /^[A-Za-z0-9._ ()@+,=~/-]{1,300}$/;

const MAX_VALUE = 64 * 1024;
const MAX_KEYS = 2000;
const MAX_PENDING_EVENTS = 200;
const MAX_EVENT_TEXT = 2000;
const MAX_FILE = 20 * 1024 * 1024;
const MAX_FILES = 1000;
const BLOB_KEEP_MS = 24 * 3600 * 1000; // unused bytes stay this long after their last upload
const BLOB_SWEEP = 5; // unused blobs dropped per upload
const MAX_ROOM_PEOPLE = 8;
const MAX_ROOM_MESSAGE = 16 * 1024;
const MAX_ROOM_RATE = 200; // messages a second from one connection
const KEY_REFETCH_GAP_MS = 60_000;
const KEY_RETRY_AFTER_FAILURE_MS = 5_000;

export default {
  async fetch(request, env) {
    try {
      return await handle(request, env);
    } catch (err) {
      console.error("apps host:", err && err.stack ? err.stack : err);
      return page(500, "Something went wrong.");
    }
  },
};

export async function handle(request, env) {
  const url = new URL(request.url);
  const segs = url.pathname.split("/").slice(1); // "" before the first slash dropped
  if (segs[0] === "_admin") return admin(request, env, url, segs.slice(1));

  const [agent, app] = segs;
  if (!NAME_RE.test(agent || "") || !NAME_RE.test(app || "")) return page(404, "No app here.");

  // 1. Who is asking. Nothing about any app is said to a request without a login.
  let subject;
  try {
    subject = await verifyLogin(request, env);
  } catch (err) {
    return page(401, "Not logged in.");
  }
  const who = await env.DB.prepare("SELECT person FROM people WHERE agent = ? AND subject = ?").bind(agent, subject.toLowerCase()).first();
  // Naming the login helps the person see which address to ask to have added.
  // It is their own, taken from the token.
  if (!who) return page(403, `You are logged in as ${subject}, but that login is not on this agent's list of people.`);
  const person = who.person;

  // 2. May this person open this app.
  const row = await env.DB.prepare("SELECT viewers, wanted FROM apps WHERE agent = ? AND name = ?").bind(agent, app).first();
  if (!row) return page(404, `No app named "${app}".`);
  const viewers = safeList(row.viewers);
  if (viewers.length > 0 && !viewers.includes(person)) return page(403, "This app is not shared with you.");

  if (segs.length === 2) {
    return new Response(null, { status: 308, headers: { Location: `/${agent}/${app}/${url.search}` } });
  }
  if (crossSite(request, url)) return page(403, "This request came from another site.");
  if (row.wanted !== "running") return page(503, `The app "${app}" is stopped.`);

  const rest = segs.slice(2);
  if (rest[0] === "_shell") return platform(request, env, url, agent, app, person, rest.slice(1));
  return staticFile(request, env, agent, app, rest);
}

// crossSite: a request that can change something, started by a page that is
// not this host's own. Sibling hostnames under one registered domain are
// "same-site", so the login cookie rides along with a request they start; the
// host has to refuse those itself. Reads pass: the browser keeps their
// responses from other origins. No header at all means not a browser page.
// A WebSocket is not covered by that: any site may open one and read from it,
// with the visitor's cookie. Browsers always name the page in Origin there, so
// it must be present and be this host.
function crossSite(request, url) {
  if (request.headers.get("Upgrade")) {
    try {
      return new URL(request.headers.get("Origin")).host.toLowerCase() !== url.host.toLowerCase();
    } catch {
      return true;
    }
  }
  if (request.method === "GET" || request.method === "HEAD") return false;
  const site = request.headers.get("Sec-Fetch-Site");
  if (site) return site !== "same-origin" && site !== "none";
  const origin = request.headers.get("Origin");
  if (origin) {
    try {
      return new URL(origin).host.toLowerCase() !== url.host.toLowerCase();
    } catch {
      return true;
    }
  }
  return false;
}

// ---------- login token ----------

let keyCache = { keys: new Map(), fetchedAt: 0, team: "" };

export function resetKeyCache() {
  keyCache = { keys: new Map(), fetchedAt: 0, team: "" };
}

function b64urlBytes(s) {
  const bin = atob(s.replace(/-/g, "+").replace(/_/g, "/") + "===".slice((s.length + 3) % 4));
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function b64urlJSON(s) {
  return JSON.parse(new TextDecoder().decode(b64urlBytes(s)));
}

function nowMs(env) {
  return typeof env.NOW === "function" ? env.NOW() : Date.now();
}

async function loginKey(env, kid) {
  const team = env.ACCESS_TEAM;
  if (keyCache.team !== team) resetKeyCache();
  keyCache.team = team;
  if (keyCache.keys.has(kid)) return keyCache.keys.get(kid);
  // Keys rotate, so an unknown id means "fetch again", but forged tokens must
  // not make the host fetch on every request.
  const now = nowMs(env);
  if (keyCache.fetchedAt && now - keyCache.fetchedAt < KEY_REFETCH_GAP_MS) throw new Error("unknown key");
  const fetchKeys = env.FETCH_KEYS || (async () => {
    const r = await fetch(`https://${team}.cloudflareaccess.com/cdn-cgi/access/certs`);
    if (!r.ok) throw new Error("certs " + r.status);
    return r.json();
  });
  let set;
  try {
    set = await fetchKeys();
  } catch (err) {
    // A failed fetch must not lock everyone out for the whole gap: try again
    // after a few seconds.
    keyCache.fetchedAt = now - KEY_REFETCH_GAP_MS + KEY_RETRY_AFTER_FAILURE_MS;
    throw err;
  }
  keyCache.fetchedAt = now;
  const keys = new Map();
  for (const jwk of set.keys || []) {
    if (jwk.kty !== "RSA" || !jwk.kid) continue;
    try {
      const key = await crypto.subtle.importKey("jwk", { kty: "RSA", n: jwk.n, e: jwk.e, alg: "RS256", ext: true },
        { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" }, false, ["verify"]);
      keys.set(jwk.kid, key);
    } catch {
      // skip a key that does not import
    }
  }
  keyCache.keys = keys;
  if (!keys.has(kid)) throw new Error("unknown key");
  return keys.get(kid);
}

// verifyLogin returns the token's subject: a lower-case email for a person, or
// a service token's name. It throws when the request is not logged in.
export async function verifyLogin(request, env) {
  if (!env.ACCESS_TEAM || !env.ACCESS_AUD) throw new Error("login not configured");
  const tok = request.headers.get("Cf-Access-Jwt-Assertion");
  if (!tok) throw new Error("no token");
  const parts = tok.split(".");
  if (parts.length !== 3) throw new Error("malformed");
  const head = b64urlJSON(parts[0]);
  if (head.alg !== "RS256") throw new Error("algorithm");
  const key = await loginKey(env, String(head.kid || ""));
  const ok = await crypto.subtle.verify("RSASSA-PKCS1-v1_5", key, b64urlBytes(parts[2]), new TextEncoder().encode(parts[0] + "." + parts[1]));
  if (!ok) throw new Error("signature");
  const c = b64urlJSON(parts[1]);
  const now = Math.floor(nowMs(env) / 1000);
  if (typeof c.exp !== "number" || now >= c.exp) throw new Error("expired");
  if (typeof c.nbf === "number" && now + 60 < c.nbf) throw new Error("not yet valid");
  if (c.iss !== `https://${env.ACCESS_TEAM}.cloudflareaccess.com`) throw new Error("issuer");
  const aud = Array.isArray(c.aud) ? c.aud : [c.aud];
  if (!aud.includes(env.ACCESS_AUD)) throw new Error("audience");
  if (typeof c.email === "string" && c.email.trim()) return c.email.trim().toLowerCase();
  if (typeof c.common_name === "string" && c.common_name) return c.common_name;
  throw new Error("names nobody");
}

// ---------- pages ----------

const FILE_SQL = "SELECT f.path, f.sha, f.ctype, b.key FROM app_files f LEFT JOIN blobs b ON b.agent = f.agent AND b.sha = f.sha " +
  "WHERE f.agent = ? AND f.app = ? AND f.path = ?";

async function staticFile(request, env, agent, app, rest) {
  if (request.method !== "GET" && request.method !== "HEAD") return page(405, "Files are read-only.");
  let path;
  try {
    path = rest.map((s) => decodeURIComponent(s)).join("/");
  } catch {
    return page(404, "Not found.");
  }
  if (path === "" || path.endsWith("/")) path += "index.html";
  if (!validPath(path)) return page(404, "Not found.");
  let f = await env.DB.prepare(FILE_SQL).bind(agent, app, path).first();
  if (!f) {
    // /dir without the slash: serve its index if there is one.
    f = await env.DB.prepare(FILE_SQL).bind(agent, app, path + "/index.html").first();
    if (f) return new Response(null, { status: 308, headers: { Location: `/${agent}/${app}/${path}/` } });
    return page(404, "Not found.");
  }
  const headers = baseHeaders({ "Content-Type": f.ctype, "Cache-Control": "no-cache", ETag: `"${f.sha}"` });
  if (request.headers.get("If-None-Match") === `"${f.sha}"`) return new Response(null, { status: 304, headers });
  if (request.method === "HEAD") return new Response(null, { status: 200, headers });
  const body = await env.FILES.get(f.key || oldFileKey(agent, app, f.path, f.sha), "stream");
  if (!body) return page(404, "Not found.");
  return new Response(body, { status: 200, headers });
}

// storeBlob makes sure the agent's bytes with this hash are in the KV store,
// once for all of its apps: KV's free plan allows 1000 writes a day, and most
// apps hold copies of the same files. Blobs are not shared between agents,
// because the hash is the daemon's word and is not checked here.
//
// Each stored copy gets a key of its own, never used again. So a key's value
// never changes (KV may serve an old value for a while), and a late delete of
// dropped bytes cannot hit the same bytes uploaded anew.
async function storeBlob(env, agent, sha, buf) {
  const now = nowMs(env);
  // Touching the row also keeps the sweep away until the file's row is in.
  const have = await env.DB.prepare("UPDATE blobs SET used_at = ? WHERE agent = ? AND sha = ? RETURNING key").bind(now, agent, sha).first();
  if (have) return;
  const key = `${agent}/_blob/${sha}@${crypto.randomUUID()}`;
  await env.FILES.put(key, buf);
  const row = await env.DB.prepare(
    "INSERT INTO blobs (agent, sha, key, used_at) VALUES (?, ?, ?, ?) ON CONFLICT(agent, sha) DO UPDATE SET used_at = excluded.used_at RETURNING key",
  ).bind(agent, sha, key, now).first();
  // Another upload of the same bytes got there first.
  if (row.key !== key) await dropKeys(env, [key]);
}

// sweepBlobs drops a few of the agent's blobs that no file uses any more.
async function sweepBlobs(env, agent) {
  const rs = await env.DB.prepare(
    "DELETE FROM blobs WHERE agent = ?1 AND sha IN (SELECT b.sha FROM blobs b WHERE b.agent = ?1 AND b.used_at < ?2 " +
    "AND NOT EXISTS (SELECT 1 FROM app_files f WHERE f.agent = b.agent AND f.sha = b.sha) LIMIT ?3) RETURNING key",
  ).bind(agent, nowMs(env) - BLOB_KEEP_MS, BLOB_SWEEP).all();
  await dropKeys(env, (rs.results || []).map((b) => b.key));
}

// dropKeys deletes stored bytes nothing points at. A failure (the free plan
// also limits deletes) leaves unreachable bytes, and must not fail the call.
async function dropKeys(env, keys) {
  const done = await Promise.allSettled(keys.map((k) => env.FILES.delete(k)));
  for (const d of done) if (d.status === "rejected") console.error("apps host: bytes not deleted:", d.reason);
}

// oldFileKey is where a file's bytes were kept before blobs: one copy per
// app. Files move to blobs as they are uploaded again.
function oldFileKey(agent, app, path, sha) {
  return `${agent}/${app}/${path}@${sha}`;
}

// validPath: a relative file path with no dotfiles, no empty or dot segments.
function validPath(path) {
  if (!PATH_RE.test(path) || path.startsWith("/") || path.endsWith("/")) return false;
  return path.split("/").every((seg) => seg !== "" && !seg.startsWith("."));
}

// ---------- platform calls ----------

async function platform(request, env, url, agent, app, person, rest) {
  const call = rest.join("/");
  if (call === "whoami") {
    if (request.method !== "GET") return json(405, { error: "use GET" });
    return json(200, { user: person, app, agent });
  }
  if (call === "data") {
    if (request.method !== "GET") return json(405, { error: "use GET, with ?prefix= to narrow" });
    return json(200, { items: await listData(env, agent, app, url.searchParams.get("prefix") || "") });
  }
  if (call.startsWith("data/")) return dataKey(request, env, agent, app, person, decodeKey(call.slice(5)));
  if (call === "event") {
    if (request.method !== "POST") return json(405, { error: "use POST" });
    const body = await readJSON(request, 16 * 1024);
    if (body.error) return json(body.status, { error: body.error });
    const ev = body.value;
    if (!ev || typeof ev !== "object") return json(400, { error: 'the body must be {"kind": "...", "text": "..."}' });
    return addEvent(env, agent, app, person, ev.kind, ev.text === undefined ? "" : ev.text);
  }
  if (call.startsWith("room/")) return room(request, env, url, agent, app, person, call.slice(5));
  return json(404, { error: "unknown platform call; there are whoami, data, data/<key>, event and room/<id>" });
}

// room connects a page to the others in the same room of the same app. The
// room's name carries the agent and the app, so no page reaches another app's
// room by its id.
function room(request, env, url, agent, app, person, id) {
  if (!env.ROOMS) return json(503, { error: "rooms are not set up on this host" });
  if (!ROOM_RE.test(id)) return json(400, { error: "a room id is 8-64 letters, digits, _ and -" });
  if ((request.headers.get("Upgrade") || "").toLowerCase() !== "websocket") return json(426, { error: "open this address as a WebSocket" });
  const asked = parseInt(url.searchParams.get("max") || "", 10) || MAX_ROOM_PEOPLE;
  const max = Math.min(Math.max(asked, 2), MAX_ROOM_PEOPLE);
  const to = new URL("https://room/");
  to.searchParams.set("by", person);
  to.searchParams.set("max", String(max));
  return env.ROOMS.get(env.ROOMS.idFromName(`${agent}/${app}/${id}`)).fetch(new Request(to, { headers: { Upgrade: "websocket" } }));
}

function decodeKey(raw) {
  try {
    return decodeURIComponent(raw);
  } catch {
    return "";
  }
}

async function listData(env, agent, app, prefix) {
  const rs = await env.DB.prepare(
    "SELECT key, value, by_user, updated_at FROM app_data WHERE agent = ? AND app = ? AND substr(key, 1, length(?)) = ? ORDER BY key LIMIT 500",
  ).bind(agent, app, prefix, prefix).all();
  return (rs.results || []).map(item);
}

function item(r) {
  let value = null;
  try {
    value = JSON.parse(r.value);
  } catch {
    // stored values are validated JSON; a broken row reads as null
  }
  return { key: r.key, value, by: r.by_user, updated_at: r.updated_at };
}

async function dataKey(request, env, agent, app, by, key) {
  if (!KEY_RE.test(key)) return json(400, { error: "a key is 1-200 characters of letters, digits and . _ : / -" });
  const get = () => env.DB.prepare("SELECT key, value, by_user, updated_at FROM app_data WHERE agent = ? AND app = ? AND key = ?").bind(agent, app, key).first();
  if (request.method === "GET") {
    const r = await get();
    return r ? json(200, item(r)) : json(404, { error: "no value for this key" });
  }
  if (request.method === "PUT") {
    const body = await readJSON(request, MAX_VALUE);
    if (body.error) return json(body.status, { error: body.error });
    if (!(await get())) {
      const n = await env.DB.prepare("SELECT COUNT(*) AS n FROM app_data WHERE agent = ? AND app = ?").bind(agent, app).first();
      if (n && n.n >= MAX_KEYS) return json(429, { error: `this app already stores ${MAX_KEYS} keys, the most it may` });
    }
    await env.DB.prepare(
      "INSERT INTO app_data (agent, app, key, value, by_user, updated_at) VALUES (?, ?, ?, ?, ?, ?) " +
      "ON CONFLICT(agent, app, key) DO UPDATE SET value = excluded.value, by_user = excluded.by_user, updated_at = excluded.updated_at",
    ).bind(agent, app, key, JSON.stringify(body.value), by, stamp(env)).run();
    return json(200, item(await get()));
  }
  if (request.method === "DELETE") {
    await env.DB.prepare("DELETE FROM app_data WHERE agent = ? AND app = ? AND key = ?").bind(agent, app, key).run();
    return json(200, { ok: true });
  }
  return json(405, { error: "use GET, PUT or DELETE" });
}

async function addEvent(env, agent, app, by, kind, text) {
  if (typeof kind !== "string" || !KIND_RE.test(kind)) return json(400, { error: '"kind" is 1-32 characters of a-z, 0-9, _ and -' });
  if (typeof text !== "string" || [...text].length > MAX_EVENT_TEXT) return json(400, { error: `"text" may be at most ${MAX_EVENT_TEXT} characters` });
  const n = await env.DB.prepare("SELECT COUNT(*) AS n FROM app_events WHERE agent = ? AND app = ?").bind(agent, app).first();
  if (n && n.n >= MAX_PENDING_EVENTS) return json(429, { error: "too many events are waiting to be read; try again later" });
  await env.DB.prepare("INSERT INTO app_events (uid, agent, app, by_user, kind, text, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
    .bind(crypto.randomUUID(), agent, app, by, kind, text, stamp(env)).run();
  return json(202, { ok: true });
}

// readJSON reads a JSON body up to limit bytes. Anything not sent as
// application/json is refused, which keeps plain cross-site forms out.
async function readJSON(request, limit) {
  const ct = (request.headers.get("Content-Type") || "").split(";")[0].trim().toLowerCase();
  if (ct !== "application/json") return { status: 415, error: "send Content-Type: application/json" };
  const buf = await request.arrayBuffer();
  if (buf.byteLength > limit) return { status: 413, error: `the body may be at most ${limit} bytes` };
  try {
    return { value: JSON.parse(new TextDecoder().decode(buf)) };
  } catch {
    return { status: 400, error: "the body must be JSON" };
  }
}

// ---------- rooms ----------

// Room is the Durable Object behind one room: it passes each text message to
// everyone else in it and stores nothing. The host itself says who is there,
// in a message no page can forge, because a page's message that starts the
// same way is dropped:
//
//   {"_room": {"event": "join" | "leave", "by": "<person>", "people": ["…"]}}
//
// The sockets are accepted for hibernation, so a room where nobody speaks
// costs no running time.
const ROOM_PREFIX = '{"_room"';

export class Room {
  constructor(ctx) {
    this.ctx = ctx;
    this.rates = new WeakMap();
  }

  async fetch(request) {
    const q = new URL(request.url).searchParams;
    const [client, server] = Object.values(new WebSocketPair());
    this.enter(server, q.get("by"), Number(q.get("max")));
    return new Response(null, { status: 101, webSocket: client });
  }

  enter(ws, by, max) {
    const full = this.others(ws).length >= max;
    this.ctx.acceptWebSocket(ws);
    ws.serializeAttachment({ by, in: !full });
    // Refused after accepting: a page cannot read the status of a WebSocket
    // that never opened, but it can read a close code.
    if (full) return ws.close(4001, "full");
    this.announce("join", by, this.others(null));
  }

  // others lists the open connections that are in the room, without ws.
  others(ws) {
    return this.ctx.getWebSockets().filter((o) => o !== ws && o.readyState === 1 && o.deserializeAttachment()?.in);
  }

  announce(event, by, list) {
    const text = JSON.stringify({ _room: { event, by, people: list.map((o) => o.deserializeAttachment().by) } });
    this.pass(text, list);
  }

  pass(text, list) {
    for (const o of list) {
      try {
        o.send(text);
      } catch {
        // it is closing; its own close event tells the others
      }
    }
  }

  webSocketMessage(ws, msg) {
    if (!ws.deserializeAttachment()?.in) return;
    if (typeof msg !== "string") return ws.close(1003, "text only");
    if (msg.length > MAX_ROOM_MESSAGE) return ws.close(1009, "message too big");
    const now = Date.now();
    let r = this.rates.get(ws);
    if (!r || now - r.since >= 1000) this.rates.set(ws, (r = { since: now, n: 0 }));
    if (++r.n > MAX_ROOM_RATE) return ws.close(1008, "too many messages");
    if (msg.startsWith(ROOM_PREFIX)) return;
    this.pass(msg, this.others(ws));
  }

  webSocketClose(ws) {
    this.gone(ws);
  }

  webSocketError(ws) {
    this.gone(ws);
  }

  gone(ws) {
    const a = ws.deserializeAttachment();
    if (!a?.in) return;
    ws.serializeAttachment({ ...a, in: false });
    try {
      ws.close(1000);
    } catch {
      // already closed
    }
    this.announce("leave", a.by, this.others(ws));
  }
}

// ---------- the daemon's side ----------

function adminTokens(env) {
  try {
    const t = JSON.parse(env.ADMIN_TOKENS || "{}");
    return t && typeof t === "object" ? t : {};
  } catch {
    return {};
  }
}

async function sameString(a, b) {
  const enc = new TextEncoder();
  const [ha, hb] = await Promise.all([crypto.subtle.digest("SHA-256", enc.encode(a)), crypto.subtle.digest("SHA-256", enc.encode(b))]);
  const x = new Uint8Array(ha), y = new Uint8Array(hb);
  let diff = 0;
  for (let i = 0; i < x.length; i++) diff |= x[i] ^ y[i];
  return diff === 0;
}

async function admin(request, env, url, segs) {
  const agent = segs[0] || "";
  const want = adminTokens(env)[agent];
  const got = (request.headers.get("Authorization") || "").replace(/^Bearer\s+/i, "");
  // One answer for "no such agent" and "wrong token".
  if (!NAME_RE.test(agent) || typeof want !== "string" || want.length < 24 || !(await sameString(got, want))) {
    return json(401, { error: "unknown agent or wrong token" });
  }
  const m = request.method;
  const rest = segs.slice(1);

  if (rest[0] === "people" && rest.length === 1 && m === "PUT") {
    const body = await readJSON(request, 64 * 1024);
    if (body.error) return json(body.status, { error: body.error });
    const people = body.value;
    if (!people || typeof people !== "object" || Array.isArray(people)) return json(400, { error: "send {subject: person}" });
    const stmts = [env.DB.prepare("DELETE FROM people WHERE agent = ?").bind(agent)];
    for (const [subject, person] of Object.entries(people)) {
      if (typeof person !== "string" || !person.trim() || !subject.trim()) return json(400, { error: "subjects and persons must be non-empty strings" });
      stmts.push(env.DB.prepare("INSERT OR REPLACE INTO people (agent, subject, person) VALUES (?, ?, ?)").bind(agent, subject.trim().toLowerCase(), person.trim()));
    }
    await env.DB.batch(stmts);
    return json(200, { ok: true, people: stmts.length - 1 });
  }

  if (rest[0] === "events") {
    if (rest.length === 1 && m === "GET") {
      const after = parseInt(url.searchParams.get("after") || "0", 10) || 0;
      const rs = await env.DB.prepare("SELECT id, uid, app, by_user, kind, text, created_at FROM app_events WHERE agent = ? AND id > ? ORDER BY id LIMIT 100").bind(agent, after).all();
      return json(200, { events: (rs.results || []).map((e) => ({ id: e.id, uid: e.uid, app: e.app, by: e.by_user, kind: e.kind, text: e.text, created_at: e.created_at })) });
    }
    if (rest[1] === "ack" && m === "POST") {
      const body = await readJSON(request, 1024);
      if (body.error) return json(body.status, { error: body.error });
      const upto = body.value && Number.isInteger(body.value.upto) ? body.value.upto : 0;
      await env.DB.prepare("DELETE FROM app_events WHERE agent = ? AND id <= ?").bind(agent, upto).run();
      return json(200, { ok: true });
    }
    return json(404, { error: "unknown events call" });
  }

  if (rest[0] === "apps" && rest.length === 1 && m === "GET") {
    const rs = await env.DB.prepare("SELECT name, viewers, wanted, updated_at FROM apps WHERE agent = ? ORDER BY name").bind(agent).all();
    return json(200, { apps: (rs.results || []).map((a) => ({ name: a.name, viewers: safeList(a.viewers), wanted: a.wanted, updated_at: a.updated_at })) });
  }

  if (rest[0] === "apps" && rest.length >= 2) {
    const app = rest[1];
    if (!NAME_RE.test(app)) return json(400, { error: "bad app name" });
    const sub = rest.slice(2);
    if (sub.length === 0 && m === "PUT") return putApp(request, env, agent, app);
    if (sub.length === 0 && m === "DELETE") return deleteApp(env, agent, app);
    const exists = await env.DB.prepare("SELECT 1 AS x FROM apps WHERE agent = ? AND name = ?").bind(agent, app).first();
    if (!exists) return json(404, { error: `no app named "${app}"` });
    if (sub[0] === "files") return adminFiles(request, env, agent, app, sub.slice(1));
    if (sub[0] === "data" && sub.length === 1 && m === "GET") {
      return json(200, { items: await listData(env, agent, app, url.searchParams.get("prefix") || "") });
    }
    if (sub[0] === "data" && sub.length > 1) return dataKey(request, env, agent, app, "agent", decodeKey(sub.slice(1).join("/")));
  }
  return json(404, { error: "unknown admin call" });
}

async function putApp(request, env, agent, app) {
  const body = await readJSON(request, 16 * 1024);
  if (body.error) return json(body.status, { error: body.error });
  const v = body.value || {};
  const viewers = Array.isArray(v.viewers) ? v.viewers : [];
  if (!viewers.every((p) => typeof p === "string" && p.trim())) return json(400, { error: '"viewers" must be a list of persons' });
  const wanted = v.wanted === "stopped" ? "stopped" : "running";
  await env.DB.prepare(
    "INSERT INTO apps (agent, name, viewers, wanted, updated_at) VALUES (?, ?, ?, ?, ?) " +
    "ON CONFLICT(agent, name) DO UPDATE SET viewers = excluded.viewers, wanted = excluded.wanted, updated_at = excluded.updated_at",
  ).bind(agent, app, JSON.stringify(viewers), wanted, stamp(env)).run();
  return json(200, { ok: true });
}

async function deleteApp(env, agent, app) {
  const rs = await env.DB.prepare("SELECT path, sha FROM app_files WHERE agent = ? AND app = ?").bind(agent, app).all();
  // The rows go first: once they are gone nothing is served. Bytes that a
  // failed delete leaves behind are unreachable, not published.
  await env.DB.batch([
    env.DB.prepare("DELETE FROM app_files WHERE agent = ? AND app = ?").bind(agent, app),
    env.DB.prepare("DELETE FROM app_data WHERE agent = ? AND app = ?").bind(agent, app),
    env.DB.prepare("DELETE FROM app_events WHERE agent = ? AND app = ?").bind(agent, app),
    env.DB.prepare("DELETE FROM apps WHERE agent = ? AND name = ?").bind(agent, app),
  ]);
  await dropKeys(env, (rs.results || []).map((f) => oldFileKey(agent, app, f.path, f.sha)));
  return json(200, { ok: true });
}

async function adminFiles(request, env, agent, app, segs) {
  const m = request.method;
  if (segs.length === 0 && m === "GET") {
    const rs = await env.DB.prepare("SELECT path, sha, size FROM app_files WHERE agent = ? AND app = ? ORDER BY path").bind(agent, app).all();
    return json(200, { files: rs.results || [] });
  }
  let path;
  try {
    path = segs.map((s) => decodeURIComponent(s)).join("/");
  } catch {
    return json(400, { error: "bad file path" });
  }
  if (!validPath(path)) return json(400, { error: `"${path}" cannot be published: no dotfiles, and only letters, digits and . _ - ( ) @ + , = ~ and spaces` });
  if (m === "PUT") {
    const buf = await request.arrayBuffer();
    if (buf.byteLength > MAX_FILE) return json(413, { error: `a file may be at most ${MAX_FILE} bytes` });
    const known = await env.DB.prepare("SELECT sha FROM app_files WHERE agent = ? AND app = ? AND path = ?").bind(agent, app, path).first();
    if (!known) {
      const n = await env.DB.prepare("SELECT COUNT(*) AS n FROM app_files WHERE agent = ? AND app = ?").bind(agent, app).first();
      if (n && n.n >= MAX_FILES) return json(429, { error: `an app may hold at most ${MAX_FILES} files` });
    }
    // The daemon sends the hash. It is only used to skip unchanged files and
    // as a cache tag, and hashing a large upload here would spend CPU time.
    const sha = (request.headers.get("X-Content-Sha256") || "").toLowerCase();
    if (!/^[0-9a-f]{64}$/.test(sha)) return json(400, { error: "send X-Content-Sha256: the file's SHA-256 in hex" });
    const ctype = contentType(path);
    await storeBlob(env, agent, sha, buf);
    await env.DB.prepare(
      "INSERT INTO app_files (agent, app, path, sha, size, ctype) VALUES (?, ?, ?, ?, ?, ?) " +
      "ON CONFLICT(agent, app, path) DO UPDATE SET sha = excluded.sha, size = excluded.size, ctype = excluded.ctype",
    ).bind(agent, app, path, sha, buf.byteLength, ctype).run();
    if (known) await dropKeys(env, [oldFileKey(agent, app, path, known.sha)]);
    await sweepBlobs(env, agent);
    return json(200, { ok: true, sha });
  }
  if (m === "DELETE") {
    const old = await env.DB.prepare("SELECT sha FROM app_files WHERE agent = ? AND app = ? AND path = ?").bind(agent, app, path).first();
    await env.DB.prepare("DELETE FROM app_files WHERE agent = ? AND app = ? AND path = ?").bind(agent, app, path).run();
    if (old) await dropKeys(env, [oldFileKey(agent, app, path, old.sha)]);
    return json(200, { ok: true });
  }
  return json(405, { error: "use GET on files, PUT or DELETE on a file" });
}

// ---------- small things ----------

const TYPES = {
  html: "text/html; charset=utf-8", htm: "text/html; charset=utf-8", css: "text/css; charset=utf-8",
  js: "text/javascript; charset=utf-8", mjs: "text/javascript; charset=utf-8", json: "application/json",
  txt: "text/plain; charset=utf-8", md: "text/plain; charset=utf-8", csv: "text/csv; charset=utf-8",
  svg: "image/svg+xml", png: "image/png", jpg: "image/jpeg", jpeg: "image/jpeg", gif: "image/gif", webp: "image/webp",
  avif: "image/avif", ico: "image/x-icon", woff: "font/woff", woff2: "font/woff2", ttf: "font/ttf",
  mp3: "audio/mpeg", m4a: "audio/mp4", wav: "audio/wav", mp4: "video/mp4", webm: "video/webm",
  pdf: "application/pdf", wasm: "application/wasm", xml: "application/xml", map: "application/json",
  webmanifest: "application/manifest+json", geojson: "application/geo+json",
};

function contentType(path) {
  const dot = path.lastIndexOf(".");
  return (dot >= 0 && TYPES[path.slice(dot + 1).toLowerCase()]) || "application/octet-stream";
}

function stamp(env) {
  return new Date(nowMs(env)).toISOString().replace(/\.\d+Z$/, "Z");
}

function safeList(text) {
  try {
    const v = JSON.parse(text);
    return Array.isArray(v) ? v : [];
  } catch {
    return [];
  }
}

function baseHeaders(extra) {
  // Pages are written by agents and share one origin with every other app.
  // Another site, including a sibling hostname under the same domain, must
  // not frame a page (and steal a tap) or load its files as a script.
  return {
    "X-Content-Type-Options": "nosniff", "Referrer-Policy": "same-origin",
    "X-Frame-Options": "SAMEORIGIN", "Content-Security-Policy": "frame-ancestors 'self'",
    "Cross-Origin-Resource-Policy": "same-origin", ...extra,
  };
}

function json(status, body) {
  return new Response(JSON.stringify(body), { status, headers: baseHeaders({ "Content-Type": "application/json", "Cache-Control": "no-store" }) });
}

// page writes a small page a person can read. It never includes app content.
function page(status, msg) {
  const safe = String(msg).replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));
  return new Response(
    `<!doctype html><meta charset=utf-8><meta name=viewport content="width=device-width, initial-scale=1"><title>${status}</title>` +
    `<body style="font:16px system-ui,sans-serif;margin:2rem;color:#111"><p>${safe}</p></body>\n`,
    { status, headers: baseHeaders({ "Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store" }) },
  );
}
