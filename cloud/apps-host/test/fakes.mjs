// Stand-ins for the Worker's bindings, for tests and the local dev server:
// D1 on node:sqlite, KV on a Map, and a login that signs its own tokens.
import { readFileSync } from "node:fs";
import { DatabaseSync } from "node:sqlite";
import { generateKeyPairSync, createSign } from "node:crypto";

const schema = readFileSync(new URL("../schema.sql", import.meta.url), "utf8");

export function fakeD1() {
  const db = new DatabaseSync(":memory:");
  db.exec(schema);
  const stmt = (sql, args = []) => ({
    bind: (...a) => stmt(sql, a),
    first: async () => db.prepare(sql).get(...args) ?? null,
    all: async () => ({ results: db.prepare(sql).all(...args) }),
    run: async () => { db.prepare(sql).run(...args); return {}; },
  });
  return { prepare: (sql) => stmt(sql), batch: async (list) => { for (const s of list) await s.run(); return []; }, raw: db };
}

// fakeKV stands in for a Workers KV namespace: values by key, read back as a
// stream or an ArrayBuffer.
export function fakeKV() {
  const m = new Map();
  return {
    put: async (k, v) => { m.set(k, new Uint8Array(v).slice()); },
    get: async (k, type) => {
      if (!m.has(k)) return null;
      const bytes = m.get(k);
      return type === "stream" ? new Blob([bytes]).stream() : bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
    },
    delete: async (k) => { m.delete(k); },
    map: m,
  };
}

const b64 = (o) => Buffer.from(JSON.stringify(o)).toString("base64url");

// testLogin makes a key pair and signs login tokens the Worker accepts when
// its key set is [jwk], its team "family" and its audience "app-tag".
export function testLogin() {
  const { publicKey, privateKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
  const jwk = { ...publicKey.export({ format: "jwk" }), kid: "k1" };
  function token(claims = {}, { key = privateKey, alg = "RS256", kid = "k1" } = {}) {
    const now = Math.floor(Date.now() / 1000);
    const body = { iss: "https://family.cloudflareaccess.com", aud: ["app-tag"], exp: now + 3600, nbf: now - 60, email: "One@Example.com", ...claims };
    for (const k of Object.keys(body)) if (body[k] === undefined) delete body[k];
    const head = b64({ alg, kid, typ: "JWT" }) + "." + b64(body);
    return head + "." + createSign("RSA-SHA256").update(head).sign(key).toString("base64url");
  }
  return { jwk, privateKey, token };
}
