---
title: LiquidityPub
layout: default
---

# LiquidityPub

**Libre currency, federated — Universal Dividend money for local communities,
no blockchain required.**

LiquidityPub lets any community run its own currency: money issued equally to
every member as a Universal Dividend, in the lineage of the Théorie Relative
de la Monnaie behind Ğ1 — but re-founded on cheap federated servers instead of
a blockchain. Each community runs a sovereign node with its own currency and
its own issuance, kept on a boring, auditable, double-entry ledger. What a
blockchain buys with global consensus and a Web of Trust, LiquidityPub buys
with something communities already have: an operator they know, and signed,
hash-linked logs that make rewritten history detectable.

## How value moves between communities

Nodes federate the way fediverse instances do: by choice, bilaterally, and
with bounded risk. Two nodes that want to trade open a **contact**: each
places a reserve of its own currency in a wallet on the other's ledger, and
those two reciprocal reserves price exchange like a constant-product market.
There is no global ledger, no global exchange rate, and no forced parity —
the rate at each contact is local, and it moves with the flows themselves.

That shape is what bounds the damage. A node that misbehaves can never take
more from a peer than the reserve that peer chose to place with it — and
dumping a currency into a pool collapses its own price on the way out. Money
is created only by each node's own published issuance policy, never at the
contact points, so no community can export its inflation to another.

## The Universal Dividend

The reference monetary policy is the TRM's: every member receives an equal
periodic dividend, calibrated so the money supply grows at a chosen rate
(Ğ1 uses roughly 10% per year), distributed equally. Newcomers are not
structurally disadvantaged, hoards quietly shrink relative to the growing
supply, and the honest unit of account is the dividend itself: "30 UD" means
the same thing in year 1 and year 20. Between two dividend currencies, UD
parity is the natural opening rate for a contact — where the market starts,
not where it is held.

Issuance is a reference model, not a mandate. A node may weight dividends,
fund a community project, or run something stranger; what the protocol
requires is that the aggregate is *published* — money supply, member count
and dividend value appear in the node's identity document and its signed
checkpoints, so peers can see how a currency behaves and price it, or stop
accepting it.

## Why no blockchain

Community currencies have a trusted operator already — the person who keeps
the LETS books, the coop treasurer. Blockchains exist to remove that operator;
they solve a trustlessness problem these communities do not have, and charge
for it in keys, fees and infrastructure. LiquidityPub takes only the cheap
part: an append-only, hash-linked log, signed checkpoints, and object
signatures that survive being served from a CDN, a static mirror, or a git
remote. Tamper-evidence, not tamper-proofness — and evidence is enough when
there is a community to present it to.

## The protocol is a membrane

LiquidityPub specifies only the contact surface: identity, signed message
envelopes, contacts, the transfer state machine, checkpoints. How a node
works inside — its ledger structure, membership policy, rate policy — is
deliberately unconstrained, and peers never depend on another node's
internals. The executable conformance suite is the source of truth, and two
independent implementations are checked against it, so the protocol cannot
be captured by one codebase:

- a **Go reference node** — a single binary for an active server;
- an **independent PHP node** — for cheap shared hosting, the profile for
  people who don't trust the big clouds and want to run on any €2 host;
- a **serverless / hosted profile** — a community's node operated by a
  clearing house under a delegated key, with the community's own static
  host as the root of trust, so firing the operator is one key revocation
  and a repointed endpoint.

Federation is pull-first: identity documents, outboxes, logs and checkpoints
are static-servable files that any peer can poll; push delivery to a live
inbox is an optimisation, never a requirement.

## Running today

LiquidityPub is live as the money layer of [Kafumu](https://kafumu.com):
its currency **CoffeeBucks (K$)** is issued as a Universal Dividend to the
members of Kafumu's groups, each group is its own node, Kafumu acts as
clearing house between them, and groups that link trade through a contact
pool seeded at dividend parity. Its identity document is public at
[kafumu.com/.well-known/liquiditypub](https://kafumu.com/.well-known/liquiditypub).

## See it live

This is not a mockup: the panel below reads the public, signed identity
document and checkpoint of Kafumu's clearing-house host, in your browser, as
you read this. The host itself has no members by design — every Kafumu group
is its own CoffeeBucks node at its own directory address
(`kafumu.com/lp/g/<group>`), with its own key, ledger and dividend, and
groups are not listed here: a community's money is its own business until it
chooses to open a contact. What the panel proves is the part that is public
on purpose: a live node, speaking this protocol, signing its checkpoints.

<div id="lp-live">
  <p><em id="lp-live-status">Loading live data from kafumu.com…</em></p>
  <ul>
    <li>Node: <strong id="lp-live-node">—</strong></li>
    <li>Protocol: <strong id="lp-live-protocol">—</strong></li>
    <li>Currency family: <strong id="lp-live-currency">—</strong></li>
    <li>Capabilities: <strong id="lp-live-capabilities">—</strong></li>
    <li>Peers: <strong id="lp-live-peers">—</strong></li>
    <li>Open contacts: <strong id="lp-live-contacts">—</strong></li>
  </ul>
</div>

## Try the pool

Every contact prices exchange with one formula:
`dst = floor( R_dst × src / (R_src + src) )`. Put numbers in and feel what a
thin pool does to a large payment — reserves are in whole units, seeded at
100 a side (a hundred days of dividend, as Kafumu links its groups):

<form id="lp-pool">
  <label>Reserve of the currency you pay in (R_src)
    <input name="rsrc" type="number" value="100" min="0"></label><br>
  <label>Reserve of the currency you receive (R_dst)
    <input name="rdst" type="number" value="100" min="0"></label><br>
  <label>You pay (src)
    <input name="src" type="number" value="10" min="0"></label>
  <p><strong id="lp-pool-out">—</strong></p>
</form>

<script src="assets/js/live.js"></script>

## Documents

- [Design Foundations](DESIGN.md) — the concept and the reasoning,
  including the alternatives that were considered and rejected, and the
  questions still open
- [Protocol Specification v0.2-draft](PROTOCOL.md) — the normative spec:
  the contact surface only
- [Protocol Tester](tester.html) — the conformance vectors run live in
  your browser, plus a checker that verifies any node's identity document
  and signed checkpoint; start there if you are building an implementation
- [Source on GitHub](https://github.com/LaPingvino/liquiditypub) — the
  conformance suite, the Go and PHP nodes, and the hosted deployment

## Status

Version 0.2-draft, under active development. The protocol and its
conformance vectors are the source of truth; feedback and independent
implementations are welcome — a second operator, on infrastructure the
author doesn't control, is the most valuable contribution the project can
currently receive.

*MIT © 2026 Joop Kiefte*
