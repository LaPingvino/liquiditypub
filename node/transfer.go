package lpnode

import (
	"fmt"
	"strings"
	"time"

	"github.com/LaPingvino/liquiditypub/conformance"
	"github.com/LaPingvino/liquiditypub/node/ledger"
)

// Transfer tracks one cross-node payment through the state machine (§7.1).
type Transfer struct {
	ID        string
	ContactID string
	Outgoing  bool // true if we are the payer

	State string // conformance state: PROPOSED/ACCEPTED/COMMITTED/SETTLED/...

	OpSeq                int64 // op_seq priced against
	FromMember, ToMember string
	SrcAmount, DstAmount int64
	Expires              string

	MyEntry   *entryProof    // our committed log entry (proof)
	PeerEntry *entryProof    // the peer's, from commit/receipt
	Receipt   map[string]any // payee: cached receipt for idempotent commit retries
}

type entryProof struct {
	LogSeq  int64
	LogHash string
}

// localPart returns the account-local part of name@host (§11).
func localPart(addr string) string {
	if i := strings.IndexByte(addr, '@'); i >= 0 {
		return addr[:i]
	}
	return addr
}

// StartTransfer is the payer entry point: price the payment against our pool
// view, open the state machine, lock the contact, and send transfer.propose.
func (n *Node) StartTransfer(peerBase, fromMember, toMember string, src int64, note string) (string, error) {
	n.mu.Lock()
	c := n.contactByBase[normBase(peerBase)]
	if c == nil || !c.Active || c.Closed {
		n.mu.Unlock()
		return "", fmt.Errorf("no active contact with %s", peerBase)
	}
	if c.ClosingWithReturn {
		n.mu.Unlock()
		return "", fmt.Errorf("contact with %s is closing: its reserves are being returned (unlink with reserve return)", peerBase)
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
	if src <= 0 {
		n.mu.Unlock()
		return "", fmt.Errorf("src_amount must be positive")
	}
	// Weak per-payment cap, payer side (§6.2 note): no single payment may
	// exceed 10% of the reserve it is priced against (our reserve of the
	// peer — the pool's src side). The payee enforces its own mirror cap
	// on dst; both directions of a weak contact end up capped.
	if n.weakContact(c) && src*10 > c.MyReserveOfPeer {
		n.mu.Unlock()
		return "", fmt.Errorf("weak-cap: payment %d exceeds 10%% of this weak contact's reserve %d: promote the link or split the payment", src, c.MyReserveOfPeer)
	}
	fm := n.members[localPart(fromMember)]
	if fm == nil || !fm.Active {
		n.mu.Unlock()
		return "", fmt.Errorf("unknown local member %q", fromMember)
	}
	if bal := n.led.Balance(ledger.MemberPrefix + fm.Name); bal < src {
		n.mu.Unlock()
		return "", fmt.Errorf("member %s balance %d < %d", fm.Name, bal, src)
	}
	dst, err := c.priceOutgoing(src)
	if err != nil {
		n.mu.Unlock()
		return "", fmt.Errorf("pricing: %w", err)
	}
	id := newID()
	state, _ := conformance.Transition("NONE", "propose")
	t := &Transfer{
		ID: id, ContactID: c.ID, Outgoing: true, State: state,
		OpSeq: c.OpSeq, FromMember: fromMember, ToMember: toMember,
		SrcAmount: src, DstAmount: dst,
		Expires: n.clock().Add(time.Hour).Format(time.RFC3339),
	}
	n.transfers[id] = t
	c.Busy, c.BusyTransfer = true, id
	env := n.buildSigned("transfer.propose", peerBase, "", map[string]any{
		"transfer_id": id,
		"contact_id":  c.ID,
		"op_seq":      c.OpSeq,
		"from_member": fromMember,
		"to_member":   toMember,
		"src_amount":  src,
		"dst_amount":  dst,
		"note":        note,
		"expires":     t.Expires,
	})
	_ = n.persistLocked()
	n.mu.Unlock()
	n.dispatch(peerBase, env)
	return id, nil
}

// rejectTransfer answers a proposal with transfer.reject (§7.2), so the payer's
// state machine advances to REJECTED and releases its contact lock — unlike a
// generic error, which would leave the payer stuck in PROPOSED until expiry.
func (n *Node) rejectTransfer(env map[string]any, transferID, code, detail string) map[string]any {
	return n.buildSigned("transfer.reject", envStr(env, "from"), envStr(env, "id"), map[string]any{
		"transfer_id": transferID,
		"code":        code,
		"detail":      detail,
	})
}

// handleTransferPropose — payee validates the proposal and accepts or rejects.
func (n *Node) handleTransferPropose(env map[string]any) map[string]any {
	p, ok := payloadOf(env)
	if !ok {
		return n.errorReply(env, "malformed", "missing payload")
	}
	tid := pStr(p, "transfer_id")
	if tid == "" {
		return n.errorReply(env, "malformed", "missing transfer_id")
	}
	c := n.contactByBase[envStr(env, "from")]
	if c == nil || !c.Active || c.Closed {
		return n.rejectTransfer(env, tid, "unknown-contact", "no active contact")
	}
	if c.ClosingWithReturn {
		return n.rejectTransfer(env, tid, "closing", "contact is closing: its reserves are being returned (unlink with reserve return)")
	}
	if c.Diverged {
		return n.rejectTransfer(env, tid, "frozen", "contact frozen: checkpoint divergence (§8.3)")
	}
	n.releaseIfBusyExpired(c)
	if c.Busy {
		return n.rejectTransfer(env, tid, "busy", "contact has an operation in flight")
	}
	opSeq, _ := pInt(p, "op_seq")
	if opSeq != c.OpSeq {
		return n.rejectTransfer(env, tid, "stale-pool", fmt.Sprintf("op_seq %d != current %d", opSeq, c.OpSeq))
	}
	toMember := pStr(p, "to_member")
	tm := n.members[localPart(toMember)]
	if tm == nil || !tm.Active {
		return n.rejectTransfer(env, tid, "unknown-member", "to_member not found")
	}
	src, ok1 := pInt(p, "src_amount")
	dst, ok2 := pInt(p, "dst_amount")
	if !ok1 || !ok2 || src <= 0 {
		return n.rejectTransfer(env, tid, "malformed", "invalid amounts")
	}
	wantDst, err := c.priceIncoming(src)
	if err != nil {
		return n.rejectTransfer(env, tid, "dust", err.Error())
	}
	if wantDst != dst {
		return n.rejectTransfer(env, tid, "price-mismatch",
			fmt.Sprintf("our price %d != proposed %d", wantDst, dst))
	}
	// Weak caps, payee side (§6.2 note): the per-payment cap on the dst
	// this payment would draw from our reserve, and the lifetime
	// net-inflow cap — the free-loan bound, 25% of our seed. Both refuse
	// with a transfer.reject (code "weak-cap") so the payer's state
	// machine advances and its contact lock releases at once.
	if n.weakContact(c) {
		if dst*10 > c.MyReserveOfPeer {
			return n.rejectTransfer(env, tid, "weak-cap",
				fmt.Sprintf("payment %d exceeds 10%% of this weak contact's reserve %d", dst, c.MyReserveOfPeer))
		}
		if c.NetInflow+dst > c.weakNetCap() {
			return n.rejectTransfer(env, tid, "weak-cap",
				fmt.Sprintf("payment would take this weak contact's net inflow to %d, over its cap %d (25%% of its seed)", c.NetInflow+dst, c.weakNetCap()))
		}
	}
	// Accept: open the state machine, lock the contact, hold the payout.
	st, _ := conformance.Transition("NONE", "propose")
	st, _ = conformance.Transition(st, "accept")
	n.transfers[tid] = &Transfer{
		ID: tid, ContactID: c.ID, Outgoing: false, State: st,
		OpSeq: opSeq, FromMember: pStr(p, "from_member"), ToMember: toMember,
		SrcAmount: src, DstAmount: dst, Expires: pStr(p, "expires"),
	}
	c.Busy, c.BusyTransfer = true, tid
	return n.buildSigned("transfer.accept", c.PeerBase, envStr(env, "id"), map[string]any{
		"transfer_id": tid,
	})
}

// handleTransferAccept — payer commits: append our leg irrevocably, update the
// pool, and send transfer.commit with the entry proof (§7.1).
func (n *Node) handleTransferAccept(env map[string]any) map[string]any {
	p, _ := payloadOf(env)
	t := n.transfers[pStr(p, "transfer_id")]
	if t == nil || !t.Outgoing {
		return n.errorReply(env, "unknown-transfer", "no matching outgoing transfer")
	}
	c := n.senderContact(env, t.ContactID)
	if c == nil {
		return n.errorReply(env, "wrong-sender", "transfer does not belong to sender")
	}
	if t.State == "COMMITTED" || t.State == "SETTLED" {
		return nil // idempotent: already committed
	}
	// A transfer whose expiry has passed must never commit: the payee may have
	// already expired its side (§7.4), and committing here would append our leg
	// with no counterpart, destroying money one-sidedly. Expire and notify.
	if n.expireIfDueLocked(t, n.clock()) {
		return n.buildSigned("transfer.abort", c.PeerBase, envStr(env, "id"), map[string]any{
			"transfer_id": t.ID,
		})
	}
	next, err := conformance.Transition(t.State, "accept")
	if err != nil {
		return n.errorReply(env, "bad-state", err.Error())
	}
	t.State = next
	rec, err := n.led.Append(ledger.Tx{
		ID:      newID(),
		Type:    ledger.TxTransferOut,
		Ref:     t.ID,
		Created: n.clock().Format(time.RFC3339),
		Entries: []ledger.Entry{
			{Account: ledger.MemberPrefix + localPart(t.FromMember), Amount: -t.SrcAmount},
			{Account: ledger.NodeWalletPrefix + c.peerToken(), Amount: t.SrcAmount},
		},
	})
	if err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	// Pool update: our reserve of the peer grows, our reserve at the peer shrinks.
	c.MyReserveOfPeer += t.SrcAmount
	c.PeerReserveOfMe -= t.DstAmount
	if err := c.applyTransfer(t.ID, t.SrcAmount, t.DstAmount); err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	t.MyEntry = &entryProof{LogSeq: rec.Seq, LogHash: rec.Hash}
	t.State, _ = conformance.Transition(t.State, "commit")
	return n.buildSigned("transfer.commit", c.PeerBase, envStr(env, "id"), map[string]any{
		"transfer_id": t.ID,
		"entry":       map[string]any{"log_seq": rec.Seq, "log_hash": rec.Hash},
	})
}

// handleTransferCommit — payee applies its leg and answers with the receipt.
// A retried commit re-sends the same receipt without re-applying (§7.1).
func (n *Node) handleTransferCommit(env map[string]any) map[string]any {
	p, _ := payloadOf(env)
	t := n.transfers[pStr(p, "transfer_id")]
	if t == nil || t.Outgoing {
		return n.errorReply(env, "unknown-transfer", "no matching incoming transfer")
	}
	c := n.senderContact(env, t.ContactID)
	if c == nil {
		return n.errorReply(env, "wrong-sender", "transfer does not belong to sender")
	}
	if t.State == "SETTLED" || t.State == "COMMITTED" {
		return t.Receipt // idempotent retry: same receipt, no re-apply
	}
	next, err := conformance.Transition(t.State, "commit")
	if err != nil {
		return n.errorReply(env, "bad-state", err.Error())
	}
	t.State = next
	if pe, ok := p["entry"].(map[string]any); ok {
		ls, _ := pInt(pe, "log_seq")
		t.PeerEntry = &entryProof{LogSeq: ls, LogHash: pStr(pe, "log_hash")}
	}
	rec, err := n.led.Append(ledger.Tx{
		ID:      newID(),
		Type:    ledger.TxTransferIn,
		Ref:     t.ID,
		Created: n.clock().Format(time.RFC3339),
		Entries: []ledger.Entry{
			{Account: ledger.NodeWalletPrefix + c.peerToken(), Amount: -t.DstAmount},
			{Account: ledger.MemberPrefix + localPart(t.ToMember), Amount: t.DstAmount},
		},
	})
	if err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	c.PeerReserveOfMe += t.SrcAmount
	c.MyReserveOfPeer -= t.DstAmount
	if err := c.applyTransfer(t.ID, t.SrcAmount, t.DstAmount); err != nil {
		return n.errorReply(env, "internal", err.Error())
	}
	// Weak-link bookkeeping (payee side, at settlement): this dst is
	// value the contact has netted us, and the payer joins the distinct
	// foreign payers the link can show at promotion time.
	c.NetInflow += t.DstAmount
	if c.ForeignPayers == nil {
		c.ForeignPayers = map[string]bool{}
	}
	c.ForeignPayers[t.FromMember] = true
	t.MyEntry = &entryProof{LogSeq: rec.Seq, LogHash: rec.Hash}
	t.State, _ = conformance.Transition(t.State, "receipt") // -> SETTLED
	c.Busy, c.BusyTransfer = false, ""
	t.Receipt = n.buildSigned("transfer.receipt", c.PeerBase, envStr(env, "id"), map[string]any{
		"transfer_id": t.ID,
		"entry":       map[string]any{"log_seq": rec.Seq, "log_hash": rec.Hash},
	})
	return t.Receipt
}

// handleTransferReceipt — payer records settlement and unlocks the contact.
func (n *Node) handleTransferReceipt(env map[string]any) map[string]any {
	p, _ := payloadOf(env)
	t := n.transfers[pStr(p, "transfer_id")]
	if t == nil || !t.Outgoing {
		return n.errorReply(env, "unknown-transfer", "no matching outgoing transfer")
	}
	c := n.senderContact(env, t.ContactID)
	if c == nil {
		return n.errorReply(env, "wrong-sender", "transfer does not belong to sender")
	}
	if t.State == "SETTLED" {
		return nil
	}
	next, err := conformance.Transition(t.State, "receipt")
	if err != nil {
		return n.errorReply(env, "bad-state", err.Error())
	}
	t.State = next
	if pe, ok := p["entry"].(map[string]any); ok {
		ls, _ := pInt(pe, "log_seq")
		t.PeerEntry = &entryProof{LogSeq: ls, LogHash: pStr(pe, "log_hash")}
	}
	if c.BusyTransfer == t.ID {
		c.Busy, c.BusyTransfer = false, ""
	}
	// Weak-link bookkeeping (payer side, at settlement): value we paid
	// out over this contact earns net-inflow headroom back.
	c.NetInflow -= t.SrcAmount
	return nil
}

// AbortTransfer lets the payer abort an outgoing transfer before it commits
// (§7.1): valid only in PROPOSED or ACCEPTED. It releases the contact lock and
// notifies the peer with transfer.abort.
func (n *Node) AbortTransfer(transferID string) error {
	n.mu.Lock()
	t := n.transfers[transferID]
	if t == nil || !t.Outgoing {
		n.mu.Unlock()
		return fmt.Errorf("no outgoing transfer %s", transferID)
	}
	next, err := conformance.Transition(t.State, "abort")
	if err != nil {
		state := t.State
		n.mu.Unlock()
		return fmt.Errorf("cannot abort in state %s: %w", state, err)
	}
	t.State = next
	var peerBase string
	var env map[string]any
	if c := n.contacts[t.ContactID]; c != nil {
		if c.BusyTransfer == t.ID {
			c.Busy, c.BusyTransfer = false, ""
		}
		peerBase = c.PeerBase
		env = n.buildSigned("transfer.abort", c.PeerBase, "", map[string]any{"transfer_id": t.ID})
	}
	_ = n.persistLocked()
	n.mu.Unlock()
	if env != nil {
		n.dispatch(peerBase, env)
	}
	return nil
}

// TransferState returns a transfer's current state (for tests/admin).
func (n *Node) TransferState(id string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if t := n.transfers[id]; t != nil {
		return t.State
	}
	return ""
}
