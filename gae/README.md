# gae — a LiquidityPub node on App Engine (Profile B)

`main.go` serves one node with the reference `node` package, configured from
`app.yaml` (no secrets there). First user: Kafumu's **CoffeeBucks (K$)**, as the
App Engine service `lp` behind kafumu.com.

- Local, on the working tree (go.work): `PORT=18093 go run ./gae` from the repo root.
- Standalone, as App Engine builds it: `cd gae && GOWORK=off go build .` — it
  needs `node` and `conformance` at a pushed tag (`node/vX.Y.Z`,
  `conformance/vX.Y.Z`); bump `go.mod` after tagging.
- Deploy: `gcloud app deploy app.yaml --project <project>`.

State lives in Datastore (namespace `lp`, `dsstore.go`) whenever a project is
known (`GOOGLE_CLOUD_PROJECT` on App Engine, or `DATASTORE_PROJECT_ID` with the
emulator): every ledger record its own entity (append-only, written once), the
rest of the snapshot in chunks under one `LPState` whose version makes the
process the single writer — a second writer exits and reloads instead of forking
the ledger. The admin token is made on first start and kept in `LPConfig`.
Tests against the emulator: `DATASTORE_EMULATOR_HOST=localhost:8432 go test ./gae/`.

**Groups** (host.go, admin.go): Kafumu's groups are each their own node on this
host — directory-based nodes (PROTOCOL §3) whose canonical base is
`https://kafumu.com/lp/g/<gid>` (stored as `g-<gid>`, registered in `LPGroup`
and opened at start); between them envelopes go in process. (Groups were
originally identified by `https://<gid>.g.kafumu.com` subdomains; Open
migrates persisted contacts from those bases to the directory bases,
preserving reserves and channel history.) `/cron/ud` pays the
dividend in the main node and every group. Public reads per group at
`/lp/g/<gid>/…`. The admin API Kafumu calls (Bearer token from `LPConfig`):
`POST /lp/admin/group {gid,name}`, `POST /lp/admin/member {gid,member}`,
`GET /lp/admin/balance?gid=&member=`, `POST /lp/admin/pay {gid,from,to,amount}`,
`POST /lp/admin/link {a,b,seed?}`, `POST /lp/admin/transfer {from_gid,from,to_gid,to,amount}`,
`GET /lp/admin/transfer?gid=&id=`, `GET /lp/admin/links?gid=`, `GET /lp/admin/quote?from_gid=&to_gid=&amount=`
(what the payee gets, priced by the pool now), `POST /lp/admin/leave {gid,member,mode,to?}`
(destroy|redistribute|give|keep), `POST /lp/admin/move {from_gid,member,to_gid,to}` (whole balance
through the pool to your account there, settled, then leave).

**Node-to-node bureaucracy** (2026-12-18): groups federate with the outside
world, not just each other. A group's sender is dual — in process for bases
on this host, real HTTP federation otherwise — every group polls its peers
(5 min; a no-op without contacts) and refreshes peer keys, and a group's
public surface takes `POST /lp/g/<gid>/lp/inbox` (signed envelopes only;
everything else stays GET-only). Contact policy: groups hold outside
proposals for a human decision (`manual`, seed 100 K$ when approved);
Kafumu's internal links are approved by the ask itself (Host.Link). The
root node's policy is the operator's, from the environment
(`LP_CONTACT_POLICY`, `LP_AUTO_ACCEPT_SEED`, `LP_AUTO_ACCEPT_MAX_SEED`,
`LP_MANUAL_SEED`; unset = refuse, as before). Operator endpoints (a `gid`
addresses a group; no `gid` addresses the root node):
`GET /lp/admin/contacts?gid=` (every contact with both reserves),
`POST /lp/admin/unlink {gid?,peer_base}` (refused while an operation is in
flight; closing settles nothing — each side keeps its reserve),
`POST /lp/admin/contact/open {gid?,peer_base,seed}`,
`GET /lp/admin/proposals?gid=`, `POST /lp/admin/proposals/approve {gid?,contact_id}`,
`POST /lp/admin/proposals/refuse {gid?,contact_id,note?}`, and
`GET /lp/admin/export?gid=` (the node's full snapshot — its exit insurance).

**Consent unlink + adjust policy** (2026-12-18): the plain unlink above has a
settling sibling — `POST /lp/admin/unlink-return {gid?,peer_base}` runs the
node's `UnlinkWithReturn` (PROTOCOL §6.4): both reserves drain back to their
treasuries, then the contact closes, as one operation. For a peer group on
this host the Host drives it (the members' ask is the consent on both sides,
like Link); for an external peer the call starts the closing and the contact
shows `closing_with_return` in `GET /lp/admin/contacts` until the other
side's drain lands — their operator's approval of it is what makes the
return mutual, and the plain unlink stays available as the escape hatch.
Adjust policy: groups hold inbound reserve *withdrawals* from outside for a
human (`LP_ADJUST_POLICY` does the same for the root; live root: `manual`).
Held adjusts share the proposals surface: `GET /lp/admin/proposals` returns
them with `kind: "adjust"` (contact proposals are `kind: "contact"`), and the
approve/refuse endpoints take `{gid?,adjust_id}` instead of `contact_id`.
Internal adjusts are not held in practice: the flows that produce them
(links, the combined unlink) carry the consent with them, and a closing's
own drains are pre-approved by the node itself.

**Weak links + one-off payments** (2026-12-18): a contact seeded at or
below the weak threshold (`LP_WEAK_SEED`, default 5 K$; root and groups)
is weak until promoted — per-payment cap 10% of the reserve, lifetime
net-inflow cap 25% of the seed, enforced by the node on its own side
(PROTOCOL §6.2 note). `GET /lp/admin/contacts` carries the weak state
(`weak`, `promoted`, `net_inflow`, `weak_net_cap`, `weak_pay_cap`,
`distinct_foreign_payers`). Endpoints: `POST /lp/admin/link-weak
{gid?,peer_base?,peer_gid?,seed?}` (peer_gid links two groups on this
host weakly, both sides at the same seed; peer_base proposes to any
node at the weak seed unless seed sizes the pool — a one-off payment
passes max(10 K$, 10x the payment)), `POST /lp/admin/promote
{gid?,peer_base}` (lifts the caps on this side; moves no money),
`POST /lp/admin/adjust {gid?,peer_base,delta,memo?}` (a reserve
adjustment — the top-up that companions a promotion), and
`POST /lp/admin/transfer-peer {gid,peer_base,from,to,amount}` (pay a
member of an external node; `to` is their full address there). Kafumu's
pay-without-a-link is a flow over these: link-weak, transfer, and
unlink-return the moment the payment settles.
