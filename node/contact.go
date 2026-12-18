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

	// AppliedAdjusts records adjust_ids the responder has already mirrored, so a
	// re-proposal under a fresh envelope id re-sends the acceptance instead of
	// double-applying the reserve delta and double-bumping op_seq (§8.4).
	AppliedAdjusts map[string]bool

	// Diverged is set when the peer's checkpoint disagrees with ours at the same
	// op_seq (§8.3): the contact is frozen for new operations until resolved out
	// of band. The signed histories make the discrepancy attributable.
	Diverged bool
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
	n.mu.Lock()
	p := n.proposals[contactID]
	if p == nil {
		n.mu.Unlock()
		return fmt.Errorf("no pending proposal %q", contactID)
	}
	seed := n.manualSeed()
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

// UnlinkContact is the operator-facing close. It refuses while an operation
// is in flight: the transfer handlers gate on Closed, so closing mid-flight
// would wedge the busy transfer instead of letting it finish — the operator
// waits for it to settle or expire, then unlinks. Closing does NOT settle
// the reserves: each side keeps custody of the reserve it holds (§6), the
// balances stay on both ledgers, and no new operations can start. Returning
// a reserve afterwards is reserve.adjust business between the two nodes, or
// RetireReserve when the peer is gone for good.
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

// handleContactClose freezes the contact on receipt (§6).
func (n *Node) handleContactClose(env map[string]any) map[string]any {
	if c := n.contactByBase[envStr(env, "from")]; c != nil {
		c.Closed = true
	}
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
