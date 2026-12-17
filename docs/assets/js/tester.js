// LiquidityPub protocol tester — a browser implementation of the conformance
// reference (conformance/reference.go), run against the project's own test
// vectors, plus a live-node checker. Written for implementers: if your node
// or your library disagrees with this page, one of you has a bug, and the
// vectors are the arbiter.
//
// Rules honoured, per the repo's AGENTS.md: no floats, ever — protocol
// integers are parsed as BigInt and all arithmetic is exact before flooring.
// Ed25519 verification is a self-contained BigInt implementation (extended
// twisted-Edwards coordinates), so the tester works in any modern browser
// with no dependencies and no network calls except the vectors and, for the
// live check, the node you ask about.
"use strict";

/* ---------- exact JSON: parse integers as BigInt ---------- */
function parseJSON(text) {
  let i = 0;
  const n = text.length;
  function ws() { while (i < n && " \t\n\r".includes(text[i])) i++; }
  function value() {
    ws();
    const c = text[i];
    if (c === "{") { i++; const o = {}; ws(); if (text[i] === "}") { i++; return o; }
      for (;;) { ws(); const k = str(); ws(); if (text[i] !== ":") throw new Error("expected :"); i++; o[k] = value(); ws();
        if (text[i] === ",") { i++; continue; } if (text[i] === "}") { i++; return o; } throw new Error("expected , or }"); } }
    if (c === "[") { i++; const a = []; ws(); if (text[i] === "]") { i++; return a; }
      for (;;) { a.push(value()); ws(); if (text[i] === ",") { i++; continue; } if (text[i] === "]") { i++; return a; } throw new Error("expected , or ]"); } }
    if (c === '"') return str();
    if (c === "t") { i += 4; return true; }
    if (c === "f") { i += 5; return false; }
    if (c === "n") { i += 4; return null; }
    return num();
  }
  function str() {
    if (text[i] !== '"') throw new Error("expected string");
    let j = i + 1, out = "";
    while (text[j] !== '"') {
      if (text[j] === "\\") {
        const e = text[j + 1];
        if (e === "u") { out += String.fromCharCode(parseInt(text.substr(j + 2, 4), 16)); j += 6; }
        else { out += { '"': '"', "\\": "\\", "/": "/", b: "\b", f: "\f", n: "\n", r: "\r", t: "\t" }[e]; j += 2; }
      } else { out += text[j]; j++; }
    }
    i = j + 1; return out;
  }
  function num() {
    let j = i;
    while (j < n && "-+0123456789.eE".includes(text[j])) j++;
    const s = text.slice(i, j); i = j;
    if (/^-?\d+$/.test(s)) return BigInt(s);
    throw new Error("non-integer number in protocol JSON: " + s + " (PROTOCOL §2 forbids floats)");
  }
  const v = value(); ws(); return v;
}

/* ---------- JCS canonical form (PROTOCOL §2 profile) ---------- */
function canonical(v) {
  if (v === null) return "null";
  if (v === true) return "true";
  if (v === false) return "false";
  if (typeof v === "bigint") return v.toString();
  if (typeof v === "string") return JSON.stringify(v);
  if (Array.isArray(v)) return "[" + v.map(canonical).join(",") + "]";
  const keys = Object.keys(v).sort();
  return "{" + keys.map(k => JSON.stringify(k) + ":" + canonical(v[k])).join(",") + "}";
}
function stripSig(env) { const o = {}; for (const k of Object.keys(env)) if (k !== "sig") o[k] = env[k]; return o; }

/* ---------- hashes ---------- */
async function sha(algo, bytes) {
  const h = await crypto.subtle.digest(algo, bytes);
  return new Uint8Array(h);
}
const sha256 = b => sha("SHA-256", b);
const sha512 = b => sha("SHA-512", b);
const utf8 = s => new TextEncoder().encode(s);
function hex(bytes) { return [...bytes].map(b => b.toString(16).padStart(2, "0")).join(""); }
function b64url(bytes) {
  let s = ""; for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}
function unb64url(s) {
  s = s.replaceAll("-", "+").replaceAll("_", "/");
  while (s.length % 4) s += "=";
  const bin = atob(s); const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}
function leInt(bytes) { let x = 0n; for (let i = bytes.length - 1; i >= 0; i--) x = (x << 8n) | BigInt(bytes[i]); return x; }

/* ---------- Ed25519 verification (pure BigInt) ---------- */
const P = (1n << 255n) - 19n;
const L = (1n << 252n) + 27742317777372353535851937790883648493n;
const mod = (a, m = P) => ((a % m) + m) % m;
function powmod(a, e, m = P) { let r = 1n; a = mod(a, m); while (e > 0n) { if (e & 1n) r = r * a % m; a = a * a % m; e >>= 1n; } return r; }
const inv = a => powmod(a, P - 2n);
const D = mod(-121665n * inv(121666n));
const I2 = powmod(2n, (P - 1n) / 4n);
// Extended coordinates (X, Y, Z, T), a = -1 twisted Edwards.
const NEUTRAL = [0n, 1n, 1n, 0n];
function ptAdd([X1, Y1, Z1, T1], [X2, Y2, Z2, T2]) {
  const A = mod((Y1 - X1) * (Y2 - X2)), B = mod((Y1 + X1) * (Y2 + X2));
  const C = mod(2n * D * T1 * T2), Dd = mod(2n * Z1 * Z2);
  const E = B - A, F = Dd - C, G = Dd + C, H = B + A;
  return [mod(E * F), mod(G * H), mod(F * G), mod(E * H)];
}
function ptDouble([X1, Y1, Z1]) {
  const A = mod(X1 * X1), B = mod(Y1 * Y1), C = mod(2n * Z1 * Z1), Dd = mod(-A);
  const E = mod((X1 + Y1) * (X1 + Y1) - A - B), G = Dd + B, F = G - C, H = Dd - B;
  return [mod(E * F), mod(G * H), mod(F * G), mod(E * H)];
}
function ptMul(pt, s) {
  let r = NEUTRAL, q = pt;
  while (s > 0n) { if (s & 1n) r = ptAdd(r, q); q = ptDouble(q); s >>= 1n; }
  return r;
}
function ptDecode(bytes) {
  const y = leInt(bytes) & ((1n << 255n) - 1n);
  const sign = Number((leInt(bytes) >> 255n) & 1n);
  const yy = mod(y * y);
  const xx = mod((yy - 1n) * inv(mod(D * yy + 1n)));
  let x = powmod(xx, (P + 3n) / 8n);
  if (mod(x * x) !== xx) x = mod(x * I2);
  if (mod(x * x) !== xx) throw new Error("invalid point encoding");
  if (Number(x & 1n) !== sign) x = P - x;
  return [x, y, 1n, mod(x * y)];
}
function ptEqAffine(a, b) {
  const ax = mod(a[0] * inv(a[2])), ay = mod(a[1] * inv(a[2]));
  const bx = mod(b[0] * inv(b[2])), by = mod(b[1] * inv(b[2]));
  return ax === bx && ay === by;
}
async function edVerify(sig, msg, pub) {
  if (sig.length !== 64 || pub.length !== 32) return false;
  const Rb = sig.slice(0, 32), s = leInt(sig.slice(32));
  if (s >= L) return false;
  let R, A;
  try { R = ptDecode(Rb); A = ptDecode(pub); } catch { return false; }
  const hBytes = new Uint8Array([...Rb, ...pub, ...msg]);
  const k = leInt(await sha512(hBytes)) % L;
  return ptEqAffine(ptMul(BASE_REAL, s), ptAdd(R, ptMul(A, k)));
}
// The real base point, decoded from its canonical compressed form.
const BASE_REAL = (() => {
  const b = new Uint8Array(32); b.fill(0x66); b[0] = 0x58; b[31] = 0x66;
  return ptDecode(b);
})();

/* ---------- reference arithmetic (conformance/reference.go) ---------- */
function poolPrice(rSrc, rDst, src) {
  if (src <= 0n) return { error: "non-positive" };
  if (rSrc <= 0n || rDst <= 0n) return { error: "empty-pool" };
  const dst = (rDst * src) / (rSrc + src);
  if (dst === 0n) return { error: "dust" };
  return { dst };
}
function udBase(supply, cPpm, weightTotal) { return (supply * cPpm) / weightTotal; }
function recipientUD(base, weight) { return (base * weight) / 1000000n; }

/* ---------- vector runners: each returns {name, pass, fail, lines[]} ---------- */
async function runPool(v) {
  const lines = []; let pass = 0;
  for (const c of v.cases) {
    const r = poolPrice(c.r_src, c.r_dst, c.src);
    const ok = c.error ? r.error === c.error : (r.dst === c.dst);
    lines.push((ok ? "✓ " : "✗ ") + c.name); if (ok) pass++;
  }
  return { name: "pool_pricing — PROTOCOL §6.2", pass, total: v.cases.length, lines };
}
async function runChannel(v) {
  let root = await sha256(utf8(v.contact_id));
  const lines = ["✓ root0 matches: " + (hex(root) === v.roots[0])];
  let pass = hex(root) === v.roots[0] ? 1 : 0;
  for (let i = 0; i < v.ops.length; i++) {
    const [t, id, s, d] = v.ops[i];
    const c = utf8(canonical([t, id, s, d]));
    const buf = new Uint8Array([...root, ...c]);
    root = await sha256(buf);
    const ok = hex(root) === v.roots[i + 1];
    lines.push((ok ? "✓ " : "✗ ") + "after op " + (i + 1) + " (" + t + ")");
    if (ok) pass++;
  }
  return { name: "channel_hash — PROTOCOL §8.2", pass, total: v.roots.length, lines };
}
async function runUD(v) {
  const lines = []; let pass = 0, total = 0;
  for (const c of v.cases) {
    const base = udBase(c.money_supply, c.c_period_ppm, c.ud_weight_total);
    const okB = base === c.ud_base; total++; if (okB) pass++;
    lines.push((okB ? "✓ " : "✗ ") + c.name + " — ud_base");
    for (const r of c.recipients) {
      const amt = recipientUD(base, r.weight);
      const ok = amt === r.amount; total++; if (ok) pass++;
      lines.push((ok ? "✓ " : "✗ ") + "  recipient weight " + r.weight.toString());
    }
  }
  return { name: "ud_reference — PROTOCOL §10", pass, total, lines };
}
async function runEnvelopeSign(v) {
  const lines = []; let pass = 0, total = 2;
  const can = canonical(stripSig(v.envelope));
  const okC = can === v.canonical;
  lines.push((okC ? "✓ " : "✗ ") + "JCS canonical form reproduces the vector byte-for-byte");
  if (okC) pass++;
  const okV = await edVerify(unb64url(v.envelope.sig.value), utf8(can), unb64url(v.public_key_b64));
  lines.push((okV ? "✓ " : "✗ ") + "ed25519 signature verifies against the vector key");
  if (okV) pass++;
  return { name: "envelope_sign — PROTOCOL §4", pass, total, lines };
}
async function validateEnvelope(env, keys, state, nowMs) {
  const key = env.sig && env.sig.key;
  if (!keys[key]) return "unknown-key";
  const can = canonical(stripSig(env));
  const ok = await edVerify(unb64url(env.sig.value), utf8(can), unb64url(keys[key]));
  if (!ok) return "bad-signature";
  if (state.seen_ids.includes(env.id)) return "duplicate";
  if (BigInt(env.seq) <= BigInt(state.last_seq)) return "stale-seq";
  const created = Date.parse(env.created);
  if (created < nowMs - 7 * 24 * 3600 * 1000) return "too-old";
  if (created > nowMs + 3600 * 1000) return "future";
  return "ok";
}
async function runEnvelopeValidation(v) {
  const lines = []; let pass = 0;
  const nowMs = Date.parse(v.now);
  for (const s of v.scenarios) {
    const got = await validateEnvelope(s.envelope, v.keys, v.state, nowMs);
    const ok = got === s.expect;
    lines.push((ok ? "✓ " : "✗ ") + s.name + " → " + got);
    if (ok) pass++;
  }
  return { name: "envelope_validation — PROTOCOL §4 order", pass, total: v.scenarios.length, lines };
}
async function runLedger(v) {
  const lines = []; let pass = 0, total = 0;
  const balances = {};
  let prev = "", headOk = true;
  for (const rec of v.records) {
    total++;
    const sum = rec.tx.entries.reduce((a, e) => a + e.amount, 0n);
    let ok = sum === 0n && rec.prev === prev;
    for (const e of rec.tx.entries) {
      balances[e.account] = (balances[e.account] || 0n) + e.amount;
      if (e.account.startsWith("node:") && balances[e.account] < 0n) ok = false;
    }
    const txm = { id: rec.tx.id, type: rec.tx.type, created: rec.tx.created, entries: rec.tx.entries };
    if (rec.tx.ref !== undefined) txm.ref = rec.tx.ref;
    const m = { seq: rec.seq, prev: rec.prev, tx: txm, member_sig: rec.member_sig };
    const h = b64url(await sha256(utf8(canonical(m))));
    if (h !== rec.hash) { ok = false; headOk = false; }
    lines.push((ok ? "✓ " : "✗ ") + "record " + rec.seq.toString() + " (" + rec.tx.type + ") balances, chain + hash");
    if (ok) pass++;
    prev = rec.hash;
  }
  total++;
  const balOk = Object.keys(v.balances).every(k => balances[k] === v.balances[k]) &&
    Object.keys(balances).length === Object.keys(v.balances).length;
  lines.push((balOk ? "✓ " : "✗ ") + "final balances + head hash " + (prev === v.head && headOk ? "match" : "MISMATCH"));
  if (balOk && prev === v.head) pass++;
  total++;
  const supply = -((balances["issuance"] || 0n) + (balances["treasury"] || 0n));
  const supOk = supply === v.money_supply;
  lines.push((supOk ? "✓ " : "✗ ") + "money_supply = −(issuance+treasury)");
  if (supOk) pass++;
  return { name: "ledger_transcript — PROTOCOL §9", pass, total, lines };
}
// The transfer state machine, hand-coded from PROTOCOL §7.1 (not from the
// vector — the vector is the check, this is the implementation under test).
function smNext(state, event) {
  const key = state + "|" + event;
  const table = {
    "NONE|propose": "PROPOSED",
    "PROPOSED|accept": "ACCEPTED", "PROPOSED|reject": "REJECTED",
    "PROPOSED|abort": "ABORTED", "PROPOSED|expire": "EXPIRED",
    "ACCEPTED|commit": "COMMITTED", "ACCEPTED|abort": "ABORTED", "ACCEPTED|expire": "EXPIRED",
    "COMMITTED|receipt": "SETTLED", "COMMITTED|commit": "COMMITTED",
    "SETTLED|commit": "SETTLED"
  };
  return table[key] || null; // null = invalid, must be rejected
}
async function runStateMachine(v) {
  const lines = []; let pass = 0;
  for (const t of v.transitions) {
    const got = smNext(t.from, t.event);
    const ok = t.invalid ? got === null : got === t.to;
    lines.push((ok ? "✓ " : "✗ ") + t.from + " + " + t.event + (t.invalid ? " rejected" : " → " + t.to));
    if (ok) pass++;
  }
  return { name: "state_machine — PROTOCOL §7.1", pass, total: v.transitions.length, lines };
}

/* ---------- live node checker ---------- */
async function checkNode(base) {
  const out = [];
  const good = (ok, label) => { out.push((ok ? "✓ " : "✗ ") + label); return ok; };
  base = base.replace(/\/+$/, "");
  let id;
  try { id = parseJSON(await (await fetch(base + "/.well-known/liquiditypub")).text()); }
  catch (e) { return ["✗ identity document could not be fetched/parsed: " + e.message]; }
  const canonicalBase = id.node && typeof id.node.base === "string" ? id.node.base.replace(/\/+$/, "") : "";
  if (canonicalBase && canonicalBase !== base) {
    out.push("• fetched via " + base + " — canonical base is " + canonicalBase + " (documents are validated against the canonical base)");
  }
  const lpField = id.lp === "0.2" ? "lp" : (id.liquiditypub === "0.2" ? "liquiditypub" : null);
  good(lpField !== null, "identity document present, protocol version 0.2 declared" +
    (lpField === "liquiditypub" ? " (in a \"liquiditypub\" field — PROTOCOL §3's example names it \"lp\"; either way, peers read it)" : ""));
  good(id.currency && id.currency.micro_units === 1000000n, "currency declares micro_units = 1,000,000");
  const keys = (id.keys || []).filter(k => !k.revoked);
  good(keys.length > 0 && keys.every(k => k.alg === "ed25519" && unb64url(k.public_key).length === 32),
    "at least one non-revoked ed25519 key, 32-byte public keys");
  good(id.endpoints && !!id.endpoints.checkpoint && !!id.endpoints.outbox && !!id.endpoints.log,
    "endpoints publish checkpoint, outbox and log");
  good(id.issuance && typeof id.issuance.current_ud === "bigint" && id.stats && typeof id.stats.money_supply === "bigint",
    "issuance + stats publish integer UD and money supply (peers price from these)");
  let cp;
  const cpPath = (id.endpoints && id.endpoints.checkpoint) || "/lp/checkpoint.json";
  try { cp = parseJSON(await (await fetch(base + cpPath)).text()); }
  catch (e) { out.push("✗ checkpoint could not be fetched/parsed: " + e.message); return out; }
  good(cp.type === "checkpoint" && cp.node === canonicalBase,
    "checkpoint present and names the canonical base" + (canonicalBase ? " (" + canonicalBase + ")" : ""));
  const frag = cp.sig && cp.sig.key ? cp.sig.key.split("#")[1] : null;
  const key = keys.find(k => k.id === "#" + frag);
  if (good(!!key, "checkpoint signed by a key listed in the identity document")) {
    const ok = await edVerify(unb64url(cp.sig.value), utf8(canonical(stripSig(cp))), unb64url(key.public_key));
    good(ok, "checkpoint signature verifies (JCS + ed25519, verified in your browser)");
  }
  good(typeof cp.log_seq === "bigint" && typeof cp.money_supply === "bigint" && Array.isArray(cp.contacts),
    "checkpoint publishes log_seq, money_supply and contacts");
  return out;
}

/* ---------- page wiring ---------- */
async function loadVector(name) {
  const res = await fetch("vectors/" + name + ".json");
  return parseJSON(await res.text());
}
async function runAllVectors() {
  const el = document.getElementById("lp-tester-results");
  el.textContent = "Running the vectors against this page's own implementation…";
  const runners = [
    ["pool_pricing", runPool], ["channel_hash", runChannel], ["ud_reference", runUD],
    ["envelope_sign", runEnvelopeSign], ["envelope_validation", runEnvelopeValidation],
    ["ledger_transcript", runLedger], ["state_machine", runStateMachine]
  ];
  let html = "", allPass = 0, allTotal = 0;
  for (const [name, fn] of runners) {
    try {
      const r = await fn(await loadVector(name));
      allPass += r.pass; allTotal += r.total;
      html += "<h3>" + r.name + " — " + r.pass + "/" + r.total + "</h3><pre>" + r.lines.join("\n") + "</pre>";
    } catch (e) {
      html += "<h3>" + name + "</h3><pre>✗ runner error: " + e.message + "</pre>";
    }
  }
  el.innerHTML = "<p><strong>Total: " + allPass + " / " + allTotal + " checks pass</strong> " +
    "in this browser, against the project's own vectors. Port the same vectors to your implementation; " +
    "when every file is green, your core arithmetic agrees with the reference.</p>" + html;
}
if (typeof document !== "undefined") {
  document.addEventListener("DOMContentLoaded", () => {
    const b = document.getElementById("lp-tester-run");
    if (b) b.addEventListener("click", runAllVectors);
    const f = document.getElementById("lp-node-check");
    const runCheck = async () => {
      const el = document.getElementById("lp-node-results");
      el.textContent = "Checking…";
      const lines = await checkNode(document.getElementById("lp-node-url").value.trim());
      el.innerHTML = "<pre>" + lines.join("\n") + "</pre>";
    };
    if (f) f.addEventListener("submit", async ev => { ev.preventDefault(); runCheck(); });
    // Deep links: ?node=<base> prefills the checker and runs it — this is
    // where a Kafumu group card's "Test this node" link lands.
    const deep = new URLSearchParams(location.search).get("node");
    if (deep) {
      const input = document.getElementById("lp-node-url");
      if (input) { input.value = deep; runCheck(); }
    }
  });
}
if (typeof module !== "undefined") {
  module.exports = { parseJSON, canonical, poolPrice, udBase, recipientUD, edVerify, unb64url, utf8,
    runPool, runChannel, runUD, runEnvelopeSign, runEnvelopeValidation, runLedger, runStateMachine, checkNode };
}
