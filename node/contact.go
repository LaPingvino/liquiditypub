package lpnode

import (
	"encoding/base64"
	"fmt"
	"sort"
	"time"

	"github.com/LaPingvino/liquiditypub/conformance"
	"github.com/LaPingvino/liquiditypub/node/ledger"
)

// Contact is one bilateral pool (PROTOCOL §6, §8). Both sides maintain an
// identical view of (proposerSeed, responderSeed, opSeq, channelRoot) and of
// both reserves, so pricing and reconciliation are deterministic functions of
// the shared operation history.
type Contact struct {
	ID       string
	PeerBase string
	PeerHost string

	IAmProposer bool
	Active      bool
	Closed      bool

	// ClosingWithReturn is the consent-unlink in progress (UnlinkWithReturn):
	// the two nodes have agreed (contact.close with return_reserves) to drain
	// both reserves back to their treasuries and only then freeze. While it
	// is set the contact takes no new transfers, but reserve adjusts — the
	// drains themselves — still flow. It finalises to Closed when both
	// reserves reach zero on this side's view. Persisted: a restart mid-flow
	// resumes the closing, it does not forget it.
	ClosingWithReturn bool

	// Seeds are recorded in each currency once, unchanging, so the seed op (op 0)
	// hashes identically on both sides regardless of who we are (§8.2).
	ProposerSeed  int64 // proposing currency
	ResponderSeed int64 // responding currency

	// Pool reserves, both mirrored (§6.2). MyReserveOfPeer is authoritative on
	// our own ledger as node:<peer>; PeerReserveOfMe mirrors the peer's custody.
	MyReserveOfPeer int64 // our currency
	PeerReserveOfMe int64 // peer currency

	OpSeq       int64    // last committed operation index; the seed is op 0
	ChannelRoot [32]byte // folds in seed + every committed transfer

	// Roots[i] is the base64 channel root after committing op i (Roots[0] is the
	// post-seed root). Retaining the history lets reconciliation compare a peer's
	// checkpoint at *its* op_seq against our root at the same index, so a genuine
	// fork (a different op committed at the same seq) is caught even when the peer
	// is behind us — not only at equal op_seq (§8.3).
	Roots []string

	// Busy holds the single in-flight operation (§6.3).
	Busy         bool
	BusyTransfer string

	// A reserve adjustment (§8.4) in flight on the proposer side: the delta is
	// applied to our ledger only once the peer accepts.
	PendingAdjustID    string
	PendingAdjustDelta int64
	// PendingAdjustEnvID is the envelope id of the in-flight reserve.adjust,
	// so a typed error answering it (a refusal, a busy/stale verdict) can be
	// recognised and the pending op released — an unanswered adjust must not
	// wedge the contact busy forever.
	PendingAdjustEnvID string

	// AppliedAdjusts records adjust_ids the responder has already mirrored, so a
	// re-proposal under a fresh envelope id re-sends the acceptance instead of
	// double-applying the reserve delta and double-bumping op_seq (§8.4).
	AppliedAdjusts map[string]bool

	// Diverged is set when the peer's checkpoint disagrees with ours at the same
	// op_seq (§8.3): the contact is frozen for new operations until resolved out
	// of band. The signed histories make the discrepancy attributable.
	Diverged bool

	// Weak-link bookkeeping (node policy, §6.2 note): a contact seeded at or
	// below this node's WeakSeedThreshold is weak until Promoted, and weak
	// contacts carry a per-payment cap and a lifetime net-inflow cap,
	// enforced on this side only (see Config.WeakSeedThreshold).

	// Promoted records the operator's decision to lift the weak caps for
	// good. The seed top-up that usually accompanies promotion is a
	// separate reserve adjustment (§8.4); promotion alone changes no
	// reserves.
	Promoted bool

	// NetInflow is the cumulative net value this contact has brought us,
	// in OUR currency: the sum of dst paid to our members by settled
	// incoming transfers, minus the sum of src our members paid out by
	// settled outgoing transfers (a reverse flow earns headroom back).
	// It equals, at any time, our seed minus our current reserve, plus
	// any net reserve adjustments — but it is tracked on its own so the
	// cap survives adjustments and restarts exactly.
	NetInflow int64

	// ForeignPayers records the distinct foreign member addresses that
	// have paid our members over this contact (settled transfers only) —
	// the evidence a weak link shows before it may be promoted: real
	// community overlap, not one whale.
	ForeignPayers map[string]bool
}

// DefaultWeakSeedThreshold is the weak-seed bound when Config does not
// set one: 5 K$ (5 days of dividend at the reference node's 1 K$/day).
const DefaultWeakSeedThreshold = 5_000_000

// ourSeed is the contact's seed in OUR currency: the proposer's seed if
// we proposed, the responder's if we responded (§6.1).
func (c *Contact) ourSeed() int64 {
	if c.IAmProposer {
		return c.ProposerSeed
	}
	return c.ResponderSeed
}

// weakSeedThreshold resolves the node's effective weak-seed bound.
func (n *Node) weakSeedThreshold() int64 {
	if n.cfg.WeakSeedThreshold != 0 {
		return n.cfg.WeakSeedThreshold
	}
	return DefaultWeakSeedThreshold
}

// WeakSeedThreshold returns the node's effective weak-seed bound (see
// Config): a contact seeded at or below it in our currency is weak
// until promoted. A negative value means no contact is ever weak.
func (n *Node) WeakSeedThreshold() int64 { return n.weakSeedThreshold() }

// weakContact reports whether the weak caps bind on c from this node's
// side: an active contact seeded at or below the threshold and not
// promoted. Classification is local (the membrane): the peer classifies
// its own side by its own threshold, and neither side can see the
// other's answer — the caps simply refuse, with a typed "weak-cap".
func (n *Node) weakContact(c *Contact) bool {
	th := n.weakSeedThreshold()
	return c != nil && c.Active && !c.Promoted && th >= 0 &&
		c.ourSeed() > 0 && c.ourSeed() <= th
}

// weakNetCap is the lifetime net-inflow cap of a contact: 25% of its
// seed in our currency.
func (c *Contact) weakNetCap() int64 { return c.ourSeed() / 4 }

// PromoteContact lifts the weak caps on a contact for good (the
// operator's decision — on Kafumu it follows the group's vote; the node
// only records it). Promotion moves no money: topping the reserve up to
// full-link size is a separate AdjustReserve. Idempotent.
func (n *Node) PromoteContact(peerBase string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.contactByBase[normBase(peerBase)]
	if c == nil {
		return fmt.Errorf("no contact with %s", peerBase)
	}
	if c.Promoted {
		return nil
	}
	c.Promoted = true
	return n.persistLocked()
}

// peerToken is this contact's §5.1 token, derived from the full canonical
// base: ledger wallets and outbox files are named by it, never by host alone.
func (c *Contact) peerToken() string { return peerToken(c.PeerBase) }

// channelRootB64 encodes the current root for checkpoints (§8.3).
func (c *Contact) channelRootB64() string {
	return base64.RawURLEncoding.EncodeToString(c.ChannelRoot[:])
}

// applySeed folds operation 0 into the channel root and sets opSeq=0 (§8.2).
func (c *Contact) applySeed() error {
	root0 := conformance.ChannelRoot0(c.ID)
	next, err := conformance.ChannelNext(root0, "seed", c.ID, c.ProposerSeed, c.ResponderSeed)
	if err != nil {
		return err
	}
	c.ChannelRoot = next
	c.OpSeq = 0
	c.recordRoot()
	return nil
}

// recordRoot appends the current root at index OpSeq, so Roots[OpSeq] always
// holds the post-op root. Caller has just set ChannelRoot/OpSeq.
func (c *Contact) recordRoot() {
	for int64(len(c.Roots)) <= c.OpSeq {
		c.Roots = append(c.Roots, "")
	}
	c.Roots[c.OpSeq] = c.channelRootB64()
}

// applyTransfer folds a committed transfer into the channel root and bumps
// opSeq. src/dst are in source and destination currency for that transfer
// (§8.2) — identical on both sides.
func (c *Contact) applyTransfer(transferID string, src, dst int64) error {
	next, err := conformance.ChannelNext(c.ChannelRoot, "transfer", transferID, src, dst)
	if err != nil {
		return err
	}
	c.ChannelRoot = next
	c.OpSeq++
	c.recordRoot()
	return nil
}

// applyAdjust folds a consensual reserve adjustment into the channel root and
// bumps opSeq (§8.4). The delta is the proposer-side reserve change; the tuple
// is identical on both sides, so the root stays consistent.
func (c *Contact) applyAdjust(adjustID string, delta int64) error {
	next, err := conformance.ChannelNext(c.ChannelRoot, "adjust", adjustID, delta, 0)
	if err != nil {
		return err
	}
	c.ChannelRoot = next
	c.OpSeq++
	c.recordRoot()
	return nil
}

// priceOutgoing computes dst_amount for a transfer we send (§6.2): we are the
// source, so R_src = our reserve of the peer, R_dst = the peer's reserve of us.
func (c *Contact) priceOutgoing(src int64) (int64, error) {
	return conformance.PoolPrice(c.MyReserveOfPeer, c.PeerReserveOfMe, src)
}

// priceIncoming computes dst_amount (our currency) for a transfer the peer
// sends us: the peer is the source, so R_src = the peer's reserve of us,
// R_dst = our reserve of the peer.
func (c *Contact) priceIncoming(src int64) (int64, error) {
	return conformance.PoolPrice(c.PeerReserveOfMe, c.MyReserveOfPeer, src)
}

// ── opening a contact ────────────────────────────────────────────────────────

// OpenContact proposes a new contact to peerBase, offering mySeed of our
// currency (§6.1). Returns the contact_id. The seed is applied on acceptance.
func (n *Node) OpenContact(peerBase string, mySeed int64, note string) (string, error) {
	if mySeed <= 0 {
		return "", fmt.Errorf("seed must be positive")
	}
	n.mu.Lock()
	peerBase = normBase(peerBase)
	if _, exists := n.contactByBase[peerBase]; exists {
		n.mu.Unlock()
		return "", fmt.Errorf("contact with %s already exists", peerBase)
	}
	id := newID()
	c := &Contact{
		ID:           id,
		PeerBase:     peerBase,
		PeerHost:     host(peerBase),
		IAmProposer:  true,
		ProposerSeed: mySeed,
	}
	n.contacts[id] = c
	n.contactByBase[peerBase] = c
	env := n.buildSigned("contact.propose", peerBase, "", map[string]any{
		"contact_id": id,
		"my_seed":    mySeed,
		"note":       note,
	})
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(peerBase, env)
	return id, nil
}

// Proposal is an inbound contact.propose held for an operator's decision
// (ContactPolicy "manual"). Nothing is booked while a proposal is pending:
// no seed leg, no contact — approval runs the exact accept path below.
type Proposal struct {
	ID           string // the proposer's contact_id
	FromBase     string // proposer's canonical base
	ProposerSeed int64  // seed offered, in the proposer's currency
	Note         string // proposer's free-text note, if any
	ProposeID    string // envelope id of the contact.propose (the accept/refuse re:)
	Received     string // RFC 3339, our clock
}

// contactPolicy resolves the effective inbound-proposal policy (see Config).
func (n *Node) contactPolicy() string {
	switch n.cfg.ContactPolicy {
	case "refuse", "auto", "manual":
		return n.cfg.ContactPolicy
	}
	if n.cfg.AutoAcceptSeed > 0 {
		return "auto"
	}
	return "refuse"
}

// manualSeed is the responder seed an approval applies (see Config).
func (n *Node) manualSeed() int64 {
	if n.cfg.ManualSeed > 0 {
		return n.cfg.ManualSeed
	}
	return n.cfg.AutoAcceptSeed
}

// PendingProposals lists the proposals awaiting an operator decision,
// oldest first. Read-only snapshot for operator surfaces.
func (n *Node) PendingProposals() []Proposal {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]Proposal, 0, len(n.proposals))
	for _, p := range n.proposals {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Received != out[j].Received {
			return out[i].Received < out[j].Received
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ApproveProposal accepts a held proposal: our seed leg is booked, the
// contact activates, and contact.accept goes out — exactly the auto-accept
// path, only later. The responder seed is the node's configured ManualSeed.
func (n *Node) ApproveProposal(contactID string) error {
	return n.ApproveProposalWithSeed(contactID, n.manualSeed())
}

// ApproveProposalWithSeed is ApproveProposal with the responder seed
// chosen by the caller — a host opening an internal weak link seeds the
// responder side at the same weak seed the proposer offered (UD parity),
// not at the node's standing manual seed for outside proposals.
func (n *Node) ApproveProposalWithSeed(contactID string, seed int64) error {
	n.mu.Lock()
	p := n.proposals[contactID]
	if p == nil {
		n.mu.Unlock()
		return fmt.Errorf("no pending proposal %q", contactID)
	}
	if seed <= 0 {
		n.mu.Unlock()
		return fmt.Errorf("no responder seed configured for manual approval (set ManualSeed or AutoAcceptSeed)")
	}
	reply, err := n.acceptProposalLocked(p.ID, p.FromBase, p.ProposerSeed, seed, p.ProposeID)
	if err != nil {
		n.mu.Unlock()
		return err
	}
	delete(n.proposals, contactID)
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(p.FromBase, reply)
	return nil
}

// RefuseProposal drops a held proposal and tells the proposer, with the
// same typed "refused" error an immediate refusal would have sent.
func (n *Node) RefuseProposal(contactID, note string) error {
	n.mu.Lock()
	p := n.proposals[contactID]
	if p == nil {
		n.mu.Unlock()
		return fmt.Errorf("no pending proposal %q", contactID)
	}
	if note == "" {
		note = "contact proposal refused by the operator"
	}
	reply := n.errorReply(map[string]any{"id": p.ProposeID, "from": p.FromBase}, "refused", note)
	delete(n.proposals, contactID)
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(p.FromBase, reply)
	return nil
}

// acceptProposalLocked books our seed leg for a proposal and builds the
// contact.accept reply. Shared by the auto path and ApproveProposal.
// Caller holds n.mu.
func (n *Node) acceptProposalLocked(id, fromBase string, proposerSeed, responderSeed int64, proposeEnvID string) (map[string]any, error) {
	c := &Contact{
		ID:            id,
		PeerBase:      fromBase,
		PeerHost:      host(fromBase),
		IAmProposer:   false,
		ProposerSeed:  proposerSeed,
		ResponderSeed: responderSeed,
	}
	// Apply our seed leg: node:<proposer> += responderSeed, from issuance (§6.1).
	if err := n.seedLedger(c.peerToken(), responderSeed); err != nil {
		return nil, err
	}
	c.MyReserveOfPeer = responderSeed // our currency, our custody
	c.PeerReserveOfMe = proposerSeed  // peer currency, mirrored
	if err := c.applySeed(); err != nil {
		return nil, err
	}
	c.Active = true
	n.contacts[id] = c
	n.contactByBase[fromBase] = c
	return n.buildSigned("contact.accept", fromBase, proposeEnvID, map[string]any{
		"contact_id": id,
		"my_seed":    responderSeed,
	}), nil
}

// handleContactPropose is the responder side. What a proposal gets is the
// node's ContactPolicy: "refuse" answers a typed refusal at once; "auto"
// accepts at once with AutoAcceptSeed (subject to AutoAcceptMaxSeed);
// "manual" holds the proposal for an operator and answers nothing yet —
// the proposer hears back only when the operator decides.
func (n *Node) handleContactPropose(env map[string]any) map[string]any {
	p, ok := payloadOf(env)
	if !ok {
		return n.errorReply(env, "malformed", "missing payload")
	}
	id := pStr(p, "contact_id")
	fromBase := envStr(env, "from")
	proposerSeed, ok := pInt(p, "my_seed")
	if !ok || proposerSeed <= 0 {
		return n.errorReply(env, "malformed", "invalid my_seed")
	}
	if _, exists := n.contactByBase[fromBase]; exists {
		return n.errorReply(env, "duplicate-contact", "already have a contact with "+fromBase)
	}
	switch n.contactPolicy() {
	case "refuse":
		return n.errorReply(env, "refused", "node does not accept contact proposals")
	case "manual":
		if _, held := n.proposals[id]; held {
			return nil // a retry of a proposal already held: still no answer
		}
		n.proposals[id] = &Proposal{
			ID: id, FromBase: fromBase, ProposerSeed: proposerSeed,
			Note: pStr(p, "note"), ProposeID: envStr(env, "id"),
			Received: n.clock().Format(time.RFC3339),
		}
		return nil // held: the decision (and its envelope) comes later
	default: // "auto"
		if max := n.cfg.AutoAcceptMaxSeed; max > 0 && proposerSeed > max {
			return n.errorReply(env, "seed-too-large", fmt.Sprintf("proposed seed %d exceeds this node's auto-accept cap %d", proposerSeed, max))
		}
		responderSeed := n.cfg.AutoAcceptSeed
		if responderSeed <= 0 {
			return n.errorReply(env, "refused", "node does not auto-accept contacts")
		}
		reply, err := n.acceptProposalLocked(id, fromBase, proposerSeed, responderSeed, envStr(env, "id"))
		if err != nil {
			return n.errorReply(env, "internal", err.Error())
		}
		return reply
	}
}

// handleContactAccept is the proposer side: record the responder seed, apply
// our own seed leg, activate the contact.
func (n *Node) handleContactAccept(env map[string]any) map[string]any {
	p, ok := payloadOf(env)
	if !ok {
		return n.errorReply(env, "malformed", "missing payload")
	}
	id := pStr(p, "contact_id")
	c := n.contacts[id]
	if c == nil || !c.IAmProposer {
		return n.errorReply(env, "unknown-contact", "no matching pending contact")
	}
	if c.PeerBase != envStr(env, "from") {
		return n.errorReply(env, "wrong-sender", "contact does not belong to sender")
	}
	if c.Active {
		return nil // idempotent: already active
	}
	responderSeed, ok := pInt(p, "my_seed")
	if !ok || responderSeed <= 0 {
		return n.errorReply(env, "malformed", "invalid my_seed")
	}
	c.ResponderSeed = responderSeed
	if err := n.seedLedger(c.peerToken(), c.ProposerSeed); err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	c.MyReserveOfPeer = c.ProposerSeed  // our currency, our custody
	c.PeerReserveOfMe = c.ResponderSeed // peer currency, mirrored
	if err := c.applySeed(); err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	c.Active = true
	return nil // acceptance needs no reply; both sides are now open
}

// CloseContact freezes new operations on a contact (§6). Existing reserves
// survive until withdrawn by consent (reserve.adjust); an in-flight operation
// is allowed to finish.
func (n *Node) CloseContact(peerBase, note string) error {
	n.mu.Lock()
	c := n.contactByBase[normBase(peerBase)]
	if c == nil {
		n.mu.Unlock()
		return fmt.Errorf("no contact with %s", peerBase)
	}
	c.Closed = true
	env := n.buildSigned("contact.close", c.PeerBase, "", map[string]any{
		"contact_id": c.ID,
		"note":       note,
	})
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(peerBase, env)
	return nil
}

// UnlinkContact is the operator-facing close. It refuses while a TRANSFER
// is in flight: the transfer handlers gate on Closed, so closing mid-flight
// would wedge the busy transfer instead of letting it finish — the operator
// waits for it to settle or expire, then unlinks. A pending outbound
// reserve.adjust of our own is different: it has booked nothing on either
// side yet, so the close abandons it (the peer may still hold it; if they
// approve it later their mirror moves alone on a closed contact, and
// RetireReserve is the cleanup — the documented price of walking away).
// That abandonment is what keeps UnlinkContact available as the escape
// hatch when a consent closing (UnlinkWithReturn) stalls: a drain held
// forever by the peer must not make the plain close unreachable.
// Closing does NOT settle the reserves: each side keeps custody of the
// reserve it holds (§6), the balances stay on both ledgers, and no new
// operations can start. Returning a reserve afterwards is reserve.adjust
// business between the two nodes (or UnlinkWithReturn, which does it as
// one operation), or RetireReserve when the peer is gone for good.
func (n *Node) UnlinkContact(peerBase, note string) error {
	n.mu.Lock()
	c := n.contactByBase[normBase(peerBase)]
	if c == nil {
		n.mu.Unlock()
		return fmt.Errorf("no contact with %s", peerBase)
	}
	if c.Closed {
		n.mu.Unlock()
		return fmt.Errorf("contact with %s is already closed", peerBase)
	}
	if c.Busy && c.PendingAdjustID != "" && c.BusyTransfer == c.PendingAdjustID {
		// Our own unanswered adjust is the only thing in flight: abandon
		// it and close (see the doc comment).
		c.Busy, c.BusyTransfer = false, ""
		c.PendingAdjustID, c.PendingAdjustDelta, c.PendingAdjustEnvID = "", 0, ""
	}
	if c.Busy {
		busy := c.BusyTransfer
		n.mu.Unlock()
		return fmt.Errorf("contact with %s has an operation in flight (transfer %s): let it settle or expire before unlinking", peerBase, busy)
	}
	c.Closed = true
	env := n.buildSigned("contact.close", c.PeerBase, "", map[string]any{
		"contact_id": c.ID,
		"note":       note,
	})
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(peerBase, env)
	return nil
}

// UnlinkWithReturn is the consent unlink: ONE operation that returns both
// reserves and then closes — never two steps, because a plain close first
// would strand the reserves (adjusts refuse on a closed contact). The flow:
//
//  1. We mark the contact ClosingWithReturn, propose our own full drain
//     (a reserve.adjust of exactly −MyReserveOfPeer) and send
//     contact.close carrying return_reserves: true.
//  2. The peer, on the close, marks ClosingWithReturn too and — once our
//     drain has been mirrored there — proposes its own full drain back.
//     (The drains are sequential, never concurrent: each side starts its
//     drain only when the other's is fully mirrored, so the channel hash
//     folds them in the same order on both sides.)
//  3. When a side observes both reserves at zero it finalises: Closed.
//
// Consent: the drains belong to a closing both operators' nodes entered,
// so under a "manual" AdjustPolicy they are pre-approved (see
// handleReserveAdjust); a withdrawal NOT part of an agreed closing stays
// held for the peer's operator — that approval is what makes a return
// mutual rather than unilateral. Asymmetric ends, honestly: a peer running
// older software ignores return_reserves and plain-closes; our drain was
// sent first precisely so it can still complete against such a peer (their
// auto-accept mirrors it), and the contact then stays ClosingWithReturn on
// our side — our reserve is back in our treasury, theirs is stranded on
// their ledger (their RetireReserve problem, not ours) — until the
// operator finishes the job with a plain UnlinkContact. If our drain is
// refused or held forever, the contact likewise stays ClosingWithReturn
// (not closed) with UnlinkContact as the escape hatch; calling
// UnlinkWithReturn again on a closing contact resumes the flow (a fresh
// drain if none is in flight, and the close re-sent).
func (n *Node) UnlinkWithReturn(peerBase, note string) error {
	n.mu.Lock()
	c := n.contactByBase[normBase(peerBase)]
	if c == nil {
		n.mu.Unlock()
		return fmt.Errorf("no contact with %s", peerBase)
	}
	if c.Closed {
		n.mu.Unlock()
		return fmt.Errorf("contact with %s is already closed", peerBase)
	}
	if !c.Active {
		n.mu.Unlock()
		return fmt.Errorf("contact with %s is not active", peerBase)
	}
	if c.Diverged {
		n.mu.Unlock()
		return fmt.Errorf("contact with %s is frozen: checkpoint divergence (§8.3)", peerBase)
	}
	n.releaseIfBusyExpired(c)
	if c.Busy {
		busy := c.BusyTransfer
		n.mu.Unlock()
		return fmt.Errorf("contact with %s has an operation in flight (%s): let it settle or expire before unlinking", peerBase, busy)
	}
	c.ClosingWithReturn = true
	var drain map[string]any
	if c.MyReserveOfPeer > 0 {
		// Our drain goes first (lower seq than the close): even a peer that
		// plain-closes on receipt has then already mirrored it.
		drain, _ = n.proposeAdjustLocked(c, -c.MyReserveOfPeer, "unlink with reserve return")
	}
	env := n.buildSigned("contact.close", c.PeerBase, "", map[string]any{
		"contact_id":      c.ID,
		"note":            note,
		"return_reserves": true,
	})
	n.advanceClosingLocked(c) // both reserves already zero: finalise at once
	_ = n.persistLocked()
	n.mu.Unlock()
	if drain != nil {
		n.dispatch(peerBase, drain)
	}
	n.dispatch(peerBase, env)
	return nil
}

// handleContactClose freezes the contact on receipt (§6). A close carrying
// return_reserves is the consent unlink instead: the contact is NOT frozen
// yet — the reserves still have to move, and adjusts refuse on a closed
// contact — so it enters ClosingWithReturn and the return flow advances
// (see UnlinkWithReturn). A plain close from a peer we are ourselves
// closing-with-return against is their escape hatch: it freezes us too.
func (n *Node) handleContactClose(env map[string]any) map[string]any {
	c := n.contactByBase[envStr(env, "from")]
	if c == nil {
		return nil
	}
	p, _ := payloadOf(env)
	if pBool(p, "return_reserves") && !c.Closed && c.Active {
		c.ClosingWithReturn = true
		// The peer's drain may have arrived just before this close and be
		// sitting held under a manual adjust policy: it belongs to this
		// closing now, so honour it (mirror + accept) before advancing.
		if h := n.closingDrainHeldLocked(c); h != nil {
			_, _ = n.applyHeldAdjustLocked(h)
		}
		n.advanceClosingLocked(c)
		n.wakePush()
		return nil
	}
	c.Closed = true
	return nil
}

// handleContactUpdate accepts a peer's unilateral parameter change (§6). It is
// informational — actual reserve changes go through reserve.adjust — so we
// acknowledge by accepting the envelope and make no state change.
func (n *Node) handleContactUpdate(env map[string]any) map[string]any {
	if c := n.contactByBase[envStr(env, "from")]; c == nil {
		return n.errorReply(env, "unknown-contact", "no contact")
	}
	return nil
}

// seedLedger books our seed leg: our node wallet for the peer grows, sourced
// from `issuance` (freshly issued; a treasury variant is pure node policy, §6.1).
func (n *Node) seedLedger(peerTok string, amount int64) error {
	_, err := n.led.Append(ledger.Tx{
		ID:      newID(),
		Type:    ledger.TxSeed,
		Created: n.clock().Format(time.RFC3339),
		Entries: []ledger.Entry{
			{Account: ledger.NodeWalletPrefix + peerTok, Amount: amount},
			{Account: ledger.AcctIssuance, Amount: -amount},
		},
	})
	return err
}

// RetireReserve returns to issuance the reserve we hold for a peer on a
// closed contact — for a peer that is gone for good (a deleted group): our
// own currency, which that peer can now never spend. Only on a closed
// contact; the supply shrinks by it. Returns the amount retired.
func (n *Node) RetireReserve(peerBase string) (int64, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.contactByBase[normBase(peerBase)]
	if c == nil {
		return 0, fmt.Errorf("no contact with %s", peerBase)
	}
	if !c.Closed {
		return 0, fmt.Errorf("contact with %s is open: close it first", peerBase)
	}
	acct := ledger.NodeWalletPrefix + c.peerToken()
	bal := n.led.Balance(acct)
	if bal <= 0 {
		return 0, nil
	}
	if _, err := n.led.Append(ledger.Tx{
		ID: newID(), Type: ledger.TxReserveRetire, Created: n.clock().Format(time.RFC3339),
		Entries: []ledger.Entry{{Account: acct, Amount: -bal}, {Account: ledger.AcctIssuance, Amount: bal}},
	}); err != nil {
		return 0, err
	}
	return bal, n.persistLocked()
}
