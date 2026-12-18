package lpnode

import "sort"

// PeerKeyIDs returns the fully-qualified ids of every key this node currently
// trusts for verification (own + peers), sorted. Intended for tests/inspection.
func (n *Node) PeerKeyIDs() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]string, 0, len(n.peerKeys))
	for k := range n.peerKeys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Host returns the node's own bare host (used to address local members).
func (n *Node) Host() string { return host(n.cfg.Base) }

// ContactActive reports whether there is an open, non-closed contact with the
// peer at peerBase.
func (n *Node) ContactActive(peerBase string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.contactByBase[normBase(peerBase)]
	return c != nil && c.Active && !c.Closed
}

// ContactByPeer returns a snapshot of the pool state for a peer, for tests and
// admin views. The bool is false when no such contact exists.
func (n *Node) ContactByPeer(peerBase string) (ContactView, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.contactByBase[normBase(peerBase)]
	if c == nil {
		return ContactView{}, false
	}
	return contactView(c), true
}

func contactView(c *Contact) ContactView {
	return ContactView{
		ID:                c.ID,
		PeerBase:          c.PeerBase,
		OpSeq:             c.OpSeq,
		ChannelRoot:       c.channelRootB64(),
		MyReserveOfPeer:   c.MyReserveOfPeer,
		PeerReserveOfMe:   c.PeerReserveOfMe,
		Active:            c.Active,
		Closed:            c.Closed,
		ClosingWithReturn: c.ClosingWithReturn,
		Busy:              c.Busy,
		Diverged:          c.Diverged,
	}
}

// Contacts lists every contact this node holds (open, pending-outbound and
// closed), sorted by peer base — the operator's view of the contact surface.
func (n *Node) Contacts() []ContactView {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]ContactView, 0, len(n.contactByBase))
	for _, c := range n.contactByBase {
		out = append(out, contactView(c))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PeerBase < out[j].PeerBase })
	return out
}

// ContactView is a read-only snapshot of a contact's pool state.
type ContactView struct {
	ID              string
	PeerBase        string
	OpSeq           int64
	ChannelRoot     string
	MyReserveOfPeer int64
	PeerReserveOfMe int64
	Active          bool
	Closed          bool
	// ClosingWithReturn: a consent unlink (UnlinkWithReturn) is in
	// progress — the reserves are draining back and the contact will
	// finalise to Closed when both reach zero. No new transfers cross it.
	ClosingWithReturn bool
	Busy              bool
	Diverged          bool
}

// Balance returns a ledger account balance (e.g. "m:alice", "node:host").
func (n *Node) Balance(account string) int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.led.Balance(account)
}

// Transparency returns the node's transparency level (§9.3).
func (n *Node) Transparency() string { return n.cfg.Transparency }

// AdminAuthorized reports whether a bearer token authorizes an admin request.
// An empty configured token means the admin API is ungated (demo default).
func (n *Node) AdminAuthorized(bearer string) bool {
	if n.cfg.AdminToken == "" {
		return true
	}
	const p = "Bearer "
	return len(bearer) > len(p) && bearer[:len(p)] == p && bearer[len(p):] == n.cfg.AdminToken
}

// IsActivePeer reports whether the given base URL (or, for root-based
// peers, bare host) is an active, non-closed contact peer — used to gate
// "peers"-level log access (§9.3).
func (n *Node) IsActivePeer(peerBaseOrHost string) bool {
	if peerBaseOrHost == "" {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.contactByBase[normBase(peerBaseOrHost)]
	if c == nil {
		c = n.contactByBase["https://"+peerBaseOrHost]
	}
	return c != nil && c.Active && !c.Closed
}
