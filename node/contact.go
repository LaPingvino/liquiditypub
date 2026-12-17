package lpnode

import (
	"encoding/base64"
	"fmt"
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

// handleContactPropose is the responder side: auto-accept using our configured
// responder seed, apply our seed leg, and answer with contact.accept.
func (n *Node) handleContactPropose(env map[string]any) map[string]any {
	p, ok := payloadOf(env)
	if !ok {
		return n.errorReply(env, "malformed", "missing payload")
	}
	responderSeed := n.cfg.AutoAcceptSeed
	if responderSeed <= 0 {
		return n.errorReply(env, "refused", "node does not auto-accept contacts")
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
		return n.errorReply(env, "internal", err.Error())
	}
	c.MyReserveOfPeer = responderSeed // our currency, our custody
	c.PeerReserveOfMe = proposerSeed  // peer currency, mirrored
	if err := c.applySeed(); err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	c.Active = true
	n.contacts[id] = c
	n.contactByBase[fromBase] = c
	return n.buildSigned("contact.accept", fromBase, envStr(env, "id"), map[string]any{
		"contact_id": id,
		"my_seed":    responderSeed,
	})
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
