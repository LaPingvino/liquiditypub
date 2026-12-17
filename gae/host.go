package main

import (
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/LaPingvino/liquiditypub/conformance"
	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/store"
)

// Host runs many nodes in one process: a clearing house (PROTOCOL §12).
// Kafumu's groups are each their own CoffeeBucks node — own key, own ledger,
// own dividend — and two groups trade only through a contact pool they chose
// to open. Between nodes on the same host, envelopes go straight from one
// node to the other (inproc): the full signed protocol, no HTTP. Each group
// is a directory-based node (PROTOCOL §3): its canonical base is
// <origin>/lp/g/<gid> — App Engine routes by path, and subdomain-per-group
// bases would all collide on this one service. Nodes are keyed by full base.
type Host struct {
	origin       string                      // e.g. "https://kafumu.com" (no trailing slash)
	legacyDomain string                      // pre-amendment subdomain domain, for state migration
	newStore     func(id string) store.Store // where a group's state lives
	cfg          func(gid, name string) lpnode.Config

	mu    sync.RWMutex
	nodes map[string]*lpnode.Node // by canonical base
	stop  chan struct{}
}

var gidRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,30}$`)

// NewHost: groups as directory-based nodes under origin, stored by
// newStore, configured by cfg. legacyDomain names the pre-amendment
// subdomain domain (<gid>.<legacyDomain>) whose persisted peer identities
// Open migrates to the directory bases.
func NewHost(origin, legacyDomain string, newStore func(string) store.Store, cfg func(gid, name string) lpnode.Config) *Host {
	return &Host{origin: strings.TrimRight(origin, "/"), legacyDomain: legacyDomain, newStore: newStore, cfg: cfg, nodes: map[string]*lpnode.Node{}, stop: make(chan struct{})}
}

// Base is a group's canonical base URL: a directory under the origin.
func (h *Host) Base(gid string) string { return h.origin + "/lp/g/" + gid }

// legacyBase is a group's pre-amendment subdomain base (migration source).
func (h *Host) legacyBase(gid string) string { return "https://" + gid + "." + h.legacyDomain }

// Group returns a running group, or nil.
func (h *Host) Group(gid string) *lpnode.Node {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.nodes[h.Base(gid)]
}

// Groups lists the open groups' ids.
func (h *Host) Groups() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.nodes))
	prefix := h.origin + "/lp/g/"
	for base := range h.nodes {
		out = append(out, strings.TrimPrefix(base, prefix))
	}
	return out
}

// migrateBases renames every open node's contact with a group from its
// legacy subdomain base to its directory base (§3 migration; reserves and
// channel history are preserved by Node.MigratePeerBase).
func (h *Host) migrateBases() {
	h.mu.RLock()
	ns := make([]*lpnode.Node, 0, len(h.nodes))
	for _, n := range h.nodes {
		ns = append(ns, n)
	}
	gids := h.Groups()
	h.mu.RUnlock()
	for _, n := range ns {
		for _, gid := range gids {
			if _, err := n.MigratePeerBase(h.legacyBase(gid), h.Base(gid)); err != nil {
				log.Printf("migrate %s -> %s on %s: %v", h.legacyBase(gid), h.Base(gid), n.Base(), err)
			}
		}
	}
}

// Open starts group gid (named name), restoring it from its store if it
// exists, creating it otherwise.
func (h *Host) Open(gid, name string) (*lpnode.Node, error) {
	if !gidRE.MatchString(gid) {
		return nil, fmt.Errorf("bad group id %q", gid)
	}
	if n := h.Group(gid); n != nil {
		return n, nil
	}
	cfg := h.cfg(gid, name)
	cfg.Base = h.Base(gid)
	n, err := lpnode.Restore(cfg, h.newStore("g-"+gid))
	if err != nil {
		return nil, err
	}
	n.SetSender(inproc{h})
	h.mu.Lock()
	if old := h.nodes[cfg.Base]; old != nil { // raced with another Open
		h.mu.Unlock()
		return old, nil
	}
	h.nodes[cfg.Base] = n
	h.mu.Unlock()
	h.migrateBases()
	n.Start()
	n.StartExpirySweeper(30*time.Second, h.stop)
	return n, nil
}

// Link opens a contact pool between two groups, a's seed in a's currency;
// b accepts with its configured seed (both a hundred dividends by default:
// UD parity, DESIGN §5 — the price floats from there).
func (h *Host) Link(a, b string, seed int64) error {
	na, nb := h.Group(a), h.Group(b)
	if na == nil || nb == nil {
		return fmt.Errorf("link %s-%s: both groups must be open", a, b)
	}
	_, err := na.OpenContact(h.Base(b), seed, "linked on Kafumu")
	return err
}

// RunUDDue issues the due dividend periods in every open group.
func (h *Host) RunUDDue() (int, error) {
	h.mu.RLock()
	ns := make([]*lpnode.Node, 0, len(h.nodes))
	for _, n := range h.nodes {
		ns = append(ns, n)
	}
	h.mu.RUnlock()
	for _, n := range ns {
		if _, err := n.RunUDDue(); err != nil {
			return 0, fmt.Errorf("%s: %w", n.Base(), err)
		}
	}
	return len(ns), nil
}

// RunUD issues one dividend period in every open group, stamped now.
func (h *Host) RunUD() (int, error) {
	h.mu.RLock()
	ns := make([]*lpnode.Node, 0, len(h.nodes))
	for _, n := range h.nodes {
		ns = append(ns, n)
	}
	h.mu.RUnlock()
	for _, n := range ns {
		if _, err := n.RunUD(); err != nil {
			return 0, fmt.Errorf("%s: %w", n.Base(), err)
		}
	}
	return len(ns), nil
}

// inproc delivers between nodes on this host (lpnode.Sender).
type inproc struct{ h *Host }

func (s inproc) node(base string) (*lpnode.Node, error) {
	s.h.mu.RLock()
	defer s.h.mu.RUnlock()
	if n := s.h.nodes[strings.TrimRight(base, "/")]; n != nil {
		return n, nil
	}
	return nil, fmt.Errorf("no node %s on this host", base)
}

func (s inproc) Deliver(peerBase string, env map[string]any) error {
	n, err := s.node(peerBase)
	if err != nil {
		return err
	}
	if v := n.ProcessInbound(env); v != conformance.VerdictOK && v != conformance.VerdictDuplicate {
		return fmt.Errorf("%s refused: %s", peerBase, v)
	}
	return nil
}

func (s inproc) FetchIdentity(peerBase string) (map[string]any, error) {
	n, err := s.node(peerBase)
	if err != nil {
		return nil, err
	}
	return n.IdentityDoc(), nil
}

func (s inproc) FetchOutbox(peerBase, myToken string) ([]map[string]any, error) {
	n, err := s.node(peerBase)
	if err != nil {
		return nil, err
	}
	return n.OutboxFor(myToken), nil
}

func (s inproc) FetchCheckpoint(peerBase string) (map[string]any, error) {
	n, err := s.node(peerBase)
	if err != nil {
		return nil, err
	}
	return n.Checkpoint(), nil
}

// Remove takes a group off this host for good (90 days with nobody in it,
// 96m): its links close on both sides and every linked group retires the
// reserve it held for it (its own currency, which the gone group can't
// spend); then the group is no longer reachable. Its stored state is the
// caller's to delete.
func (h *Host) Remove(gid string) error {
	d := h.Group(gid)
	if d == nil {
		return fmt.Errorf("no group %q", gid)
	}
	for _, other := range h.Groups() {
		o := h.Group(other)
		if other == gid || o == nil {
			continue
		}
		if _, ok := o.ContactByPeer(h.Base(gid)); !ok {
			continue
		}
		_ = d.CloseContact(h.Base(other), "group deleted")
		_ = o.CloseContact(h.Base(gid), "group deleted")
		if _, err := o.RetireReserve(h.Base(gid)); err != nil {
			return fmt.Errorf("%s: retire the reserve for %s: %w", other, gid, err)
		}
	}
	h.mu.Lock()
	delete(h.nodes, h.Base(gid))
	h.mu.Unlock()
	return nil
}
