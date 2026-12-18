package lpnode

import (
	"fmt"
	"sort"
	"time"

	"github.com/LaPingvino/liquiditypub/node/ledger"
)

// Reserve adjustments (PROTOCOL §8.4) — consensual liquidity changes outside
// pricing: top-ups, withdrawals, or recording out-of-band settlement. The
// proposer changes its own committed reserve (node:<peer>) by my_delta; the
// counterpart books to `treasury`. The peer mirrors the change and both fold
// the operation into the channel hash. Like a transfer it is one contact
// operation and respects the busy lock (§6.3).

// adjustPolicy resolves the effective inbound-adjust policy (see Config).
func (n *Node) adjustPolicy() string {
	if n.cfg.AdjustPolicy == "manual" {
		return "manual"
	}
	return "auto"
}

// AdjustReserve proposes changing our own reserve for a peer by delta
// (positive = top-up, negative = withdraw), sourced from/returned to treasury.
// The delta is applied to our ledger only after the peer accepts.
func (n *Node) AdjustReserve(peerBase string, delta int64, memo string) (string, error) {
	n.mu.Lock()
	c := n.contactByBase[normBase(peerBase)]
	if c == nil || !c.Active || c.Closed {
		n.mu.Unlock()
		return "", fmt.Errorf("no active contact with %s", peerBase)
	}
	if c.Diverged {
		n.mu.Unlock()
		return "", fmt.Errorf("contact frozen: checkpoint divergence (§8.3)")
	}
	n.releaseIfBusyExpired(c)
	if c.Busy {
		busy := c.BusyTransfer // read under the lock (the race detector caught a read after Unlock)
		n.mu.Unlock()
		return "", fmt.Errorf("contact busy (§6.3): op %s in flight", busy)
	}
	if delta == 0 {
		n.mu.Unlock()
		return "", fmt.Errorf("delta must be non-zero")
	}
	if c.MyReserveOfPeer+delta < 0 {
		have := c.MyReserveOfPeer
		n.mu.Unlock()
		return "", fmt.Errorf("withdrawal exceeds reserve: %d + %d < 0", have, delta)
	}
	env, adjustID := n.proposeAdjustLocked(c, delta, memo)
	if env == nil {
		n.mu.Unlock()
		return "", fmt.Errorf("cannot propose the adjustment now")
	}
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(peerBase, env)
	return adjustID, nil
}

// proposeAdjustLocked books an outbound reserve.adjust on c: the busy lock
// (§6.3), the pending-op record, and the signed envelope (already in the
// outbox). Callers guarantee the preconditions (active, unclosed,
// undiverged, not busy, delta non-zero and covered by our reserve); it
// returns a nil envelope if they do not hold. Caller holds n.mu and
// persists + dispatches.
func (n *Node) proposeAdjustLocked(c *Contact, delta int64, memo string) (map[string]any, string) {
	if c == nil || !c.Active || c.Closed || c.Diverged || c.Busy || delta == 0 || c.MyReserveOfPeer+delta < 0 {
		return nil, ""
	}
	adjustID := newID()
	c.Busy, c.BusyTransfer = true, adjustID
	c.PendingAdjustID, c.PendingAdjustDelta = adjustID, delta
	env := n.buildSigned("reserve.adjust", c.PeerBase, "", map[string]any{
		"contact_id": c.ID,
		"op_seq":     c.OpSeq,
		"adjust_id":  adjustID,
		"my_delta":   delta,
		"memo":       memo,
	})
	c.PendingAdjustEnvID = envStr(env, "id")
	return env, adjustID
}

// HeldAdjust is an inbound reserve.adjust held for an operator's decision
// (AdjustPolicy "manual", withdrawals only). Nothing is booked while an
// adjust is held: no mirror, no accept — approval runs the exact mirror
// path below, only later. While a proposal is outstanding the proposer's
// own busy lock (§6.3) freezes the contact on BOTH sides (their ops wait
// on the answer; our outbound ops bounce off their lock), so the op_seq
// the adjust pinned is still the contact's op_seq when it is decided.
type HeldAdjust struct {
	ID          string // the proposer's adjust_id
	ContactID   string
	FromBase    string // proposer's canonical base
	Delta       int64  // the proposer's reserve change (negative: a withdrawal)
	Memo        string
	AdjustEnvID string // envelope id of the reserve.adjust (the refusal re:)
	Received    string // RFC 3339, our clock
}

// PendingAdjusts lists the held adjusts awaiting an operator decision,
// oldest first. Read-only snapshot for operator surfaces.
func (n *Node) PendingAdjusts() []HeldAdjust {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]HeldAdjust, 0, len(n.heldAdjusts))
	for _, h := range n.heldAdjusts {
		out = append(out, *h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Received != out[j].Received {
			return out[i].Received < out[j].Received
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ApproveAdjust mirrors a held adjust and answers reserve.accept — exactly
// the auto path, only later. If the approved adjust was the peer's drain
// in a closing-with-return, the closing advances (our own drain starts).
func (n *Node) ApproveAdjust(adjustID string) error {
	n.mu.Lock()
	h := n.heldAdjusts[adjustID]
	if h == nil {
		n.mu.Unlock()
		return fmt.Errorf("no held adjust %q", adjustID)
	}
	accept, err := n.applyHeldAdjustLocked(h)
	if err != nil {
		n.mu.Unlock()
		return err
	}
	if c := n.contactByBase[h.FromBase]; c != nil {
		n.advanceClosingLocked(c)
	}
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(h.FromBase, accept)
	return nil
}

// RefuseAdjust drops a held adjust and tells the proposer, with the same
// typed "refused" error an immediate refusal would have sent. Nothing was
// booked, so nothing is undone; the proposer's pending op is released by
// the error (see noteAdjustError).
func (n *Node) RefuseAdjust(adjustID, note string) error {
	n.mu.Lock()
	h := n.heldAdjusts[adjustID]
	if h == nil {
		n.mu.Unlock()
		return fmt.Errorf("no held adjust %q", adjustID)
	}
	if note == "" {
		note = "reserve adjustment refused by the operator"
	}
	reply := n.errorReply(map[string]any{"id": h.AdjustEnvID, "from": h.FromBase}, "refused", note)
	delete(n.heldAdjusts, adjustID)
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(h.FromBase, reply)
	return nil
}

// applyHeldAdjustLocked mirrors a held adjust on its contact and builds
// the reserve.accept. Shared by ApproveAdjust and by the closing flow
// (a drain that belongs to an agreed closing is honoured the moment the
// close lands). Caller holds n.mu, persists, and dispatches the accept.
func (n *Node) applyHeldAdjustLocked(h *HeldAdjust) (map[string]any, error) {
	c := n.contactByBase[h.FromBase]
	if c == nil || c.ID != h.ContactID {
		return nil, fmt.Errorf("held adjust %q: no matching contact", h.ID)
	}
	if c.Closed {
		return nil, fmt.Errorf("held adjust %q: contact with %s is closed", h.ID, h.FromBase)
	}
	if c.PeerReserveOfMe+h.Delta < 0 {
		return nil, fmt.Errorf("held adjust %q: withdrawal exceeds the mirrored reserve now", h.ID)
	}
	c.PeerReserveOfMe += h.Delta // the proposer's own reserve, mirrored here
	if err := c.applyAdjust(h.ID, h.Delta); err != nil {
		return nil, err
	}
	if c.AppliedAdjusts == nil {
		c.AppliedAdjusts = map[string]bool{}
	}
	c.AppliedAdjusts[h.ID] = true
	delete(n.heldAdjusts, h.ID)
	return n.buildSigned("reserve.accept", c.PeerBase, h.AdjustEnvID, map[string]any{
		"contact_id": c.ID,
		"adjust_id":  h.ID,
	}), nil
}

// closingDrainHeldLocked finds the peer's held adjust that IS this
// contact's closing drain: a full withdrawal of the mirrored reserve.
// Anything else (a partial withdrawal, a top-up) is not part of the
// agreed closing and stays the operator's separate decision.
func (n *Node) closingDrainHeldLocked(c *Contact) *HeldAdjust {
	if c.PeerReserveOfMe <= 0 {
		return nil
	}
	for _, h := range n.heldAdjusts {
		if h.ContactID == c.ID && h.FromBase == c.PeerBase && h.Delta == -c.PeerReserveOfMe {
			return h
		}
	}
	return nil
}

// advanceClosingLocked moves a closing-with-return forward after any
// reserve change on the contact: finalise when both reserves are zero,
// or — the peer's drain fully mirrored here and ours still committed —
// start our own drain. The drains are sequential by construction (see
// UnlinkWithReturn), so the channel hash folds them in the same order on
// both sides. Caller holds n.mu.
func (n *Node) advanceClosingLocked(c *Contact) {
	if !c.ClosingWithReturn || c.Closed || !c.Active {
		return
	}
	if c.MyReserveOfPeer == 0 && c.PeerReserveOfMe == 0 {
		if !c.Busy {
			c.Closed = true
		}
		return
	}
	if c.PeerReserveOfMe == 0 && c.MyReserveOfPeer > 0 && !c.Busy && !c.Diverged {
		if env, _ := n.proposeAdjustLocked(c, -c.MyReserveOfPeer, "unlink with reserve return"); env != nil {
			n.wakePush()
		}
	}
}

// noteAdjustError releases our pending outbound adjust when the peer
// answers it with a typed error (refused, busy, stale-pool, …): the
// adjust was not mirrored, so the pending op is simply over — without
// this, an unanswered adjust would wedge the contact busy forever.
func (n *Node) noteAdjustError(env map[string]any) {
	re := envStr(env, "re")
	if re == "" {
		return
	}
	c := n.contactByBase[envStr(env, "from")]
	if c == nil || c.PendingAdjustID == "" || c.PendingAdjustEnvID != re {
		return
	}
	if c.BusyTransfer == c.PendingAdjustID {
		c.Busy, c.BusyTransfer = false, ""
	}
	c.PendingAdjustID, c.PendingAdjustDelta, c.PendingAdjustEnvID = "", 0, ""
}

// handleReserveAdjust — responder mirrors the proposer's reserve change and
// answers with reserve.accept. The proposer's reserve is our PeerReserveOfMe.
// Under a "manual" AdjustPolicy a withdrawal is instead HELD for the
// operator (nothing booked, no answer) — unless it is the full drain of a
// closing-with-return both nodes have entered, which is pre-approved:
// entering the closing was the consent.
func (n *Node) handleReserveAdjust(env map[string]any) map[string]any {
	p, ok := payloadOf(env)
	if !ok {
		return n.errorReply(env, "malformed", "missing payload")
	}
	c := n.contactByBase[envStr(env, "from")]
	if c == nil || !c.Active || c.Closed {
		return n.errorReply(env, "unknown-contact", "no active contact")
	}
	if c.Diverged {
		return n.errorReply(env, "frozen", "contact frozen: checkpoint divergence (§8.3)")
	}
	n.releaseIfBusyExpired(c)
	if c.Busy {
		return n.errorReply(env, "busy", "contact has an operation in flight")
	}
	opSeq, _ := pInt(p, "op_seq")
	if opSeq != c.OpSeq {
		return n.errorReply(env, "stale-pool", fmt.Sprintf("op_seq %d != current %d", opSeq, c.OpSeq))
	}
	adjustID := pStr(p, "adjust_id")
	delta, ok := pInt(p, "my_delta")
	if !ok || delta == 0 {
		return n.errorReply(env, "malformed", "invalid my_delta")
	}
	if c.AppliedAdjusts[adjustID] {
		// Already mirrored under a previous envelope id: re-acknowledge without
		// re-applying so the proposer can recover a lost accept idempotently.
		return n.buildSigned("reserve.accept", c.PeerBase, envStr(env, "id"), map[string]any{
			"contact_id": c.ID,
			"adjust_id":  adjustID,
		})
	}
	if c.PeerReserveOfMe+delta < 0 {
		return n.errorReply(env, "insufficient-reserve", "withdrawal exceeds mirrored reserve")
	}
	// The consent gate (§8.4): under a manual adjust policy a withdrawal
	// waits for the operator — nothing booked, no answer yet. Exceptions:
	// top-ups (they only add the proposer's own commitment), and the full
	// drain of a closing-with-return both nodes have entered (pre-approved:
	// entering the closing was the consent). A re-delivery of an adjust
	// already held (same adjust_id, fresh envelope) is still just held.
	preApproved := c.ClosingWithReturn && delta == -c.PeerReserveOfMe
	if delta < 0 && n.adjustPolicy() == "manual" && !preApproved {
		if _, held := n.heldAdjusts[adjustID]; !held {
			n.heldAdjusts[adjustID] = &HeldAdjust{
				ID: adjustID, ContactID: c.ID, FromBase: c.PeerBase,
				Delta: delta, Memo: pStr(p, "memo"), AdjustEnvID: envStr(env, "id"),
				Received: n.clock().Format(time.RFC3339),
			}
		}
		return nil // held: the decision (and its envelope) comes later
	}
	c.PeerReserveOfMe += delta // the proposer's own reserve, mirrored here
	if err := c.applyAdjust(adjustID, delta); err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	if c.AppliedAdjusts == nil {
		c.AppliedAdjusts = map[string]bool{}
	}
	c.AppliedAdjusts[adjustID] = true
	accept := n.buildSigned("reserve.accept", c.PeerBase, envStr(env, "id"), map[string]any{
		"contact_id": c.ID,
		"adjust_id":  adjustID,
	})
	// If this was the peer's closing drain, the closing advances — our own
	// drain may start here. The accept is built FIRST so the channel
	// delivers it before any drain envelope (the peer's busy lock depends
	// on the order).
	n.advanceClosingLocked(c)
	return accept
}

// handleReserveAccept — proposer commits the adjustment to its ledger.
func (n *Node) handleReserveAccept(env map[string]any) map[string]any {
	p, ok := payloadOf(env)
	if !ok {
		return n.errorReply(env, "malformed", "missing payload")
	}
	c := n.contactByBase[envStr(env, "from")]
	if c == nil {
		return n.errorReply(env, "unknown-contact", "no contact")
	}
	adjustID := pStr(p, "adjust_id")
	if c.PendingAdjustID != adjustID {
		return nil // idempotent / unknown adjustment: nothing pending
	}
	delta := c.PendingAdjustDelta
	if _, err := n.led.Append(ledger.Tx{
		ID:      newID(),
		Type:    ledger.TxReserveAdjust,
		Ref:     adjustID,
		Created: n.clock().Format(time.RFC3339),
		Entries: []ledger.Entry{
			{Account: ledger.NodeWalletPrefix + c.peerToken(), Amount: delta},
			{Account: ledger.AcctTreasury, Amount: -delta},
		},
	}); err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	c.MyReserveOfPeer += delta
	if err := c.applyAdjust(adjustID, delta); err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	c.Busy, c.BusyTransfer = false, ""
	c.PendingAdjustID, c.PendingAdjustDelta, c.PendingAdjustEnvID = "", 0, ""
	// Our drain (if this was one) has landed: the closing may now be
	// complete on this side's view.
	n.advanceClosingLocked(c)
	return nil
}
