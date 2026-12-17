---
layout: default
title: Protocol Tester
---

# Protocol tester

Building an implementation? This page is the fastest way to find out whether
your core agrees with the reference — and it is also the fastest way to check
a live node you are thinking of peering with.

The matrix-ecosystem lesson LiquidityPub borrows: an ecosystem bootstraps
when "does mine talk to yours?" has a cheap, public, mechanical answer. Here
that answer is the conformance vectors — the protocol's executable spec —
plus this page, which runs them in your browser.

## 1. The vectors, run live in your browser

The button below fetches the project's own
[conformance vectors](https://github.com/LaPingvino/liquiditypub/tree/main/conformance/vectors)
and runs them against a small JavaScript implementation of the reference
semantics (JCS canonicalisation, exact BigInt pool pricing, the channel hash
chain, the UD formula, ed25519 envelope validation in the spec's order, the
ledger transcript, the transfer state machine) — an implementation written
for this page, independent of the Go and PHP nodes.

<button id="lp-tester-run" type="button">Run the conformance vectors</button>

<div id="lp-tester-results" markdown="0"><p>Not run yet.</p></div>

To test **your** implementation: take the same seven JSON files
(`pool_pricing`, `channel_hash`, `ud_reference`, `envelope_sign`,
`envelope_validation`, `ledger_transcript`, `state_machine`) and feed them to
your code. The rule from the repo's agent guide applies: never edit a vector
to make an implementation pass — a mismatch is a bug in the implementation,
or a spec issue to raise.

## 2. Check a live node

Enter a node's base URL. The checker fetches its identity document and
checkpoint and verifies them in your browser — including the checkpoint's
ed25519 signature over its JCS canonical form, against the keys the node
itself publishes. (The node must send CORS headers on its public reads, as
Kafumu's does; if the fetch is blocked, that is itself a finding.)

<form id="lp-node-check">
  <label>Node base URL
    <input id="lp-node-url" type="url" value="https://kafumu.com" size="32" required>
  </label>
  <button type="submit">Check node</button>
</form>

<div id="lp-node-results" markdown="0"><p>Not run yet.</p></div>

## Kafumu communities

Every Kafumu community (group) is its own LiquidityPub node with a
directory-based base: `https://kafumu.com/lp/g/<group-id>`. Paste that
address above — or follow the **Test this node** link on the group's card in
Kafumu, which lands here with the address filled in and the check already
running. The root node at `https://kafumu.com` is the host, not a community:
communities live under `/lp/g/`.

## 3. From green vectors to a peer

1. Your core passes all seven vector files.
2. Your node serves `/.well-known/liquiditypub` and `/lp/checkpoint.json`,
   signed, and passes the live check above.
3. Open a contact with an existing node: exchange identity documents, seed a
   pool on both sides, and compare channel roots after transfers in both
   directions (`lpconform <a> <b>` in the reference repo does exactly this).
4. Tell the operator of the other node. Federation is pull-based and
   permissionless at the protocol level — but a hello is still good manners.

<script src="assets/js/tester.js"></script>
