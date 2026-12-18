package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/datastore"
	"github.com/LaPingvino/liquiditypub/conformance"
	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/httpapi"
	"github.com/LaPingvino/liquiditypub/node/ledger"
)

// lpGroup is a group's registry entry (namespace lp): which group nodes this
// host opens at start. The group's money lives in its own node store.
type lpGroup struct {
	Name      string    `datastore:"name,noindex"`
	CreatedAt time.Time `datastore:"created_at,noindex"`
	// Renamed by its members (96k); empty = the default.
	Currency string `datastore:"currency,noindex"`
	Symbol   string `datastore:"symbol,noindex"`
	// EmptySince: when its last member left (zero while anyone is in it);
	// 90 days later the group is deleted (96m).
	EmptySince time.Time `datastore:"empty_since"`
}

// GroupGrace is how long a group with nobody in it waits for someone to
// come back with an invite before it is deleted.
const GroupGrace = 90 * 24 * time.Hour

// markEmpty records whether a group has anyone in it (after a leave or a join).
func markEmpty(ctx context.Context, db *datastore.Client, gid string, n *lpnode.Node) {
	if db == nil {
		return
	}
	empty := n.ActiveMembers() == 0
	k := groupKey(gid)
	db.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		var g lpGroup
		if err := tx.Get(k, &g); err != nil {
			return err
		}
		switch {
		case empty && g.EmptySince.IsZero():
			g.EmptySince = time.Now().UTC()
		case !empty && !g.EmptySince.IsZero():
			g.EmptySince = time.Time{}
		default:
			return nil
		}
		_, err := tx.Put(k, &g)
		return err
	})
}

// sweepGroups deletes groups that have had nobody in them for GroupGrace:
// links closed and reserves retired (Host.Remove), then their stored state
// and registry entry. Returns how many went.
func sweepGroups(ctx context.Context, db *datastore.Client, h *Host, now time.Time) (int, error) {
	var gs []lpGroup
	keys, err := db.GetAll(ctx, datastore.NewQuery("LPGroup").Namespace(ns).FilterField("empty_since", ">", time.Time{}).FilterField("empty_since", "<", now.Add(-GroupGrace)), &gs)
	if err != nil {
		return 0, err
	}
	gone := 0
	for _, k := range keys {
		gid := k.Name
		if n := h.Group(gid); n != nil && n.ActiveMembers() > 0 { // someone came back meanwhile
			continue
		}
		if h.Group(gid) != nil {
			if err := h.Remove(gid); err != nil {
				return gone, err
			}
		}
		if err := NewDSStore(db, "g-"+gid).Delete(ctx); err != nil {
			return gone, err
		}
		if err := db.Delete(ctx, k); err != nil {
			return gone, err
		}
		log.Printf("group %s deleted: nobody in it for %s", gid, GroupGrace)
		gone++
	}
	return gone, nil
}

func groupKey(gid string) *datastore.Key {
	k := datastore.NameKey("LPGroup", gid, nil)
	k.Namespace = ns
	return k
}

// openGroups opens every registered group (at start).
func openGroups(ctx context.Context, db *datastore.Client, h *Host) error {
	var gs []lpGroup
	q := datastore.NewQuery("LPGroup").Namespace(ns)
	keys, err := db.GetAll(ctx, q, &gs)
	if err != nil {
		return err
	}
	for i, k := range keys {
		n, err := h.Open(k.Name, gs[i].Name)
		if err != nil {
			return fmt.Errorf("group %s: %w", k.Name, err)
		}
		n.SetIdentity("", gs[i].Currency, gs[i].Symbol)
	}
	log.Printf("opened %d groups", len(keys))
	return nil
}

// adminAPI is what Kafumu's app calls (Authorization: Bearer <token from
// LPConfig>): groups, members, balances, payments. Everything a member does
// goes through Kafumu, which knows who is signed in; this side only checks
// the token. db is nil when running without Datastore (groups then live in
// memory only).
func adminAPI(h *Host, root *lpnode.Node, db *datastore.Client, token string) http.Handler {
	mux := http.NewServeMux()
	auth := func(f func(w http.ResponseWriter, r *http.Request) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			out, err := f(w, r)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			json.NewEncoder(w).Encode(out)
		}
	}
	group := func(gid string) (*lpnode.Node, error) {
		if n := h.Group(gid); n != nil {
			return n, nil
		}
		return nil, fmt.Errorf("no group %q", gid)
	}
	// nodeFor resolves the node an operator call addresses: no gid (or the
	// root's own) means the host's root node; a gid means that group.
	nodeFor := func(gid string) (*lpnode.Node, error) {
		if gid == "" {
			if root == nil {
				return nil, fmt.Errorf("no root node on this host")
			}
			return root, nil
		}
		return group(gid)
	}
	// contactJSON renders one contact for operator surfaces, naming the
	// peer group when the peer is a group on this host.
	contactJSON := func(cv lpnode.ContactView) map[string]any {
		out := map[string]any{
			"peer_base":           cv.PeerBase,
			"contact_id":          cv.ID,
			"active":              cv.Active,
			"closed":              cv.Closed,
			"closing_with_return": cv.ClosingWithReturn,
			"busy":                cv.Busy,
			"diverged":            cv.Diverged,
			"op_seq":              cv.OpSeq,
			"my_reserve_of_peer":  cv.MyReserveOfPeer,
			"peer_reserve_of_me":  cv.PeerReserveOfMe,
			// Weak-link state (node policy, §6.2 note): whether the caps
			// bind on this side, the net inflow against its cap, and the
			// distinct foreign payers a promotion vote can look at.
			"weak":                    cv.Weak,
			"promoted":                cv.Promoted,
			"net_inflow":              cv.NetInflow,
			"weak_net_cap":            cv.WeakNetCap,
			"weak_pay_cap":            cv.WeakPayCap,
			"distinct_foreign_payers": cv.DistinctForeignPayers,
		}
		if strings.HasPrefix(cv.PeerBase, h.origin+"/lp/g/") {
			gid := strings.TrimPrefix(cv.PeerBase, h.origin+"/lp/g/")
			out["gid"] = gid
			out["name"] = nodeName(h.Group(gid))
			out["internal"] = true
		}
		return out
	}
	body := func(r *http.Request, v any) error {
		return json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(v)
	}

	// POST {gid, name}: start a group (its own node, its own K$ and dividend).
	mux.HandleFunc("POST /lp/admin/group", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ Gid, Name string }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if h.Group(in.Gid) != nil {
			return nil, fmt.Errorf("group %q exists", in.Gid)
		}
		if _, err := h.Open(in.Gid, in.Name); err != nil {
			return nil, err
		}
		if db != nil {
			if _, err := db.Put(r.Context(), groupKey(in.Gid), &lpGroup{Name: in.Name, CreatedAt: time.Now().UTC()}); err != nil {
				return nil, err
			}
		}
		return map[string]string{"gid": in.Gid, "base": h.Base(in.Gid)}, nil
	}))
	// POST {gid, member}: a member joins (receives the dividend from now on).
	mux.HandleFunc("POST /lp/admin/member", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ Gid, Member string }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := group(in.Gid)
		if err != nil {
			return nil, err
		}
		defer markEmpty(r.Context(), db, in.Gid, n)
		if n.MemberKnown(in.Member) && !n.MemberActive(in.Member) { // rejoining (96i)
			return map[string]bool{"ok": true, "rejoined": true}, n.Reactivate(in.Member)
		}
		return map[string]bool{"ok": true}, n.AddMember(in.Member, "", 0)
	}))
	// GET ?gid=&member=: balance (micro-units) and the current dividend.
	mux.HandleFunc("GET /lp/admin/balance", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		n, err := group(r.FormValue("gid"))
		if err != nil {
			return nil, err
		}
		m := r.FormValue("member")
		cp := n.Checkpoint()
		return map[string]any{"member": m, "active": n.MemberActive(m), "balance": n.Balance(ledger.MemberPrefix + m),
			"current_ud": cp["current_ud"], "members": n.ActiveMembers(), "money_supply": cp["money_supply"]}, nil
	}))
	// POST {gid, from, to, amount}: a payment inside a group.
	mux.HandleFunc("POST /lp/admin/pay", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid, From, To string
			Amount        int64
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := group(in.Gid)
		if err != nil {
			return nil, err
		}
		rec, err := n.Pay(in.From, in.To, in.Amount)
		if err != nil {
			return nil, err
		}
		return map[string]any{"log_seq": rec.Seq}, nil
	}))
	// POST {a, b, seed}: link two groups (a contact pool at UD parity).
	mux.HandleFunc("POST /lp/admin/link", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			A, B string
			Seed int64
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if in.Seed <= 0 {
			in.Seed = 100_000_000
		}
		return map[string]bool{"ok": true}, h.Link(in.A, in.B, in.Seed)
	}))
	// POST {from_gid, from, to_gid, to, amount}: pay across linked groups,
	// priced by their pool; GET ?gid=&id= for its state.
	mux.HandleFunc("POST /lp/admin/transfer", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			FromGid string `json:"from_gid"`
			From    string
			ToGid   string `json:"to_gid"`
			To      string
			Amount  int64
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		a, err := group(in.FromGid)
		if err != nil {
			return nil, err
		}
		b, err := group(in.ToGid)
		if err != nil {
			return nil, err
		}
		id, err := a.StartTransfer(h.Base(in.ToGid), in.From+"@"+a.Host(), in.To+"@"+b.Host(), in.Amount, "")
		if err != nil {
			return nil, err
		}
		return map[string]string{"id": id}, nil
	}))
	mux.HandleFunc("GET /lp/admin/transfer", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		n, err := group(r.FormValue("gid"))
		if err != nil {
			return nil, err
		}
		return map[string]string{"state": n.TransferState(r.FormValue("id"))}, nil
	}))
	// GET ?gid=: the groups gid is linked with (an active pool), with names.
	mux.HandleFunc("GET /lp/admin/links", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		gid := r.FormValue("gid")
		n, err := group(gid)
		if err != nil {
			return nil, err
		}
		out := []map[string]string{}
		for _, other := range h.Groups() {
			if other != gid && n.ContactActive(h.Base(other)) {
				out = append(out, map[string]string{"gid": other, "name": nodeName(h.Group(other))})
			}
		}
		return out, nil
	}))
	// GET ?gid=: every contact of a node (the root when gid is empty) —
	// internal groups and external nodes alike, open and closed, with the
	// reserves on both sides. The operator's view of the contact surface.
	mux.HandleFunc("GET /lp/admin/contacts", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		n, err := nodeFor(r.FormValue("gid"))
		if err != nil {
			return nil, err
		}
		out := []map[string]any{}
		for _, cv := range n.Contacts() {
			out = append(out, contactJSON(cv))
		}
		return out, nil
	}))
	// POST {gid?, peer_base}: unlink — close the contact with a peer. The
	// node refuses while an operation is in flight. Closing settles nothing:
	// each side keeps the reserve it holds; the peer is told (contact.close).
	mux.HandleFunc("POST /lp/admin/unlink", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid      string `json:"gid"`
			PeerBase string `json:"peer_base"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := nodeFor(in.Gid)
		if err != nil {
			return nil, err
		}
		if err := n.UnlinkContact(in.PeerBase, "unlinked by the operator"); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	}))
	// POST {gid?, peer_base}: unlink WITH reserve return — the consent
	// unlink (§6.4) as one operation: both reserves drain back to their
	// treasuries, then the contact closes. A peer group on this host is
	// driven by the Host, which carries the consent to both sides at
	// once (like Link); any other peer is the node's own flow — its
	// operator's approval of our drain is what makes the return mutual,
	// so for an external peer this call starts the closing and the
	// contact shows closing_with_return until it completes (or the
	// plain unlink finishes it as the escape hatch).
	mux.HandleFunc("POST /lp/admin/unlink-return", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid      string `json:"gid"`
			PeerBase string `json:"peer_base"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if in.Gid != "" && strings.HasPrefix(in.PeerBase, h.origin+"/lp/g/") {
			if other := strings.TrimPrefix(in.PeerBase, h.origin+"/lp/g/"); h.Group(other) != nil {
				return map[string]bool{"ok": true}, h.UnlinkWithReturn(in.Gid, other)
			}
		}
		n, err := nodeFor(in.Gid)
		if err != nil {
			return nil, err
		}
		if err := n.UnlinkWithReturn(in.PeerBase, "unlinked with reserve return by the operator"); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	}))
	// POST {gid?, peer_base, seed}: open a contact to any node, internal or
	// external — the operator surface OpenContact never had on this host.
	mux.HandleFunc("POST /lp/admin/contact/open", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid      string `json:"gid"`
			PeerBase string `json:"peer_base"`
			Seed     int64  `json:"seed"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := nodeFor(in.Gid)
		if err != nil {
			return nil, err
		}
		id, err := n.OpenContact(in.PeerBase, in.Seed, "opened by the operator")
		if err != nil {
			return nil, err
		}
		return map[string]string{"contact_id": id}, nil
	}))
	// POST {gid?, peer_base?, peer_gid?, seed?}: open a WEAK contact —
	// seeded at the node's weak seed unless seed says otherwise (a
	// one-off payment sizes its pool: max(10 K$, 10x the payment)).
	// peer_gid links two groups on this host weakly: both sides at the
	// same seed (Host.LinkWeak), so the caps bind both ways. peer_base
	// proposes to any node; the peer's own seed is its own policy.
	mux.HandleFunc("POST /lp/admin/link-weak", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid      string `json:"gid"`
			PeerBase string `json:"peer_base"`
			PeerGid  string `json:"peer_gid"`
			Seed     int64  `json:"seed"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if in.PeerGid != "" {
			if in.Gid == "" {
				return nil, fmt.Errorf("peer_gid needs a gid")
			}
			return map[string]bool{"ok": true}, h.LinkWeak(in.Gid, in.PeerGid, in.Seed)
		}
		n, err := nodeFor(in.Gid)
		if err != nil {
			return nil, err
		}
		seed := in.Seed
		if seed <= 0 {
			seed = n.WeakSeedThreshold()
		}
		id, err := n.OpenContact(in.PeerBase, seed, "weak link")
		if err != nil {
			return nil, err
		}
		return map[string]string{"contact_id": id}, nil
	}))
	// POST {gid?, peer_base}: promote a contact — lift its weak caps on
	// this node's side, for good. Moves no money (a reserve top-up is a
	// separate adjust).
	mux.HandleFunc("POST /lp/admin/promote", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid      string `json:"gid"`
			PeerBase string `json:"peer_base"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		if in.Gid != "" {
			return map[string]bool{"ok": true}, h.Promote(in.Gid, in.PeerBase)
		}
		n, err := nodeFor(in.Gid)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, n.PromoteContact(in.PeerBase)
	}))
	// POST {gid?, peer_base, delta, memo?}: propose a reserve adjustment
	// (§8.4) — a top-up (the usual companion of a promotion) or a
	// withdrawal. The peer's answer follows its own adjust policy.
	mux.HandleFunc("POST /lp/admin/adjust", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid      string `json:"gid"`
			PeerBase string `json:"peer_base"`
			Delta    int64  `json:"delta"`
			Memo     string `json:"memo"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := nodeFor(in.Gid)
		if err != nil {
			return nil, err
		}
		id, err := n.AdjustReserve(in.PeerBase, in.Delta, in.Memo)
		if err != nil {
			return nil, err
		}
		return map[string]string{"adjust_id": id}, nil
	}))
	// POST {gid, peer_base, from, to, amount}: pay a member of an
	// EXTERNAL node across the group's contact with it, priced by the
	// pool. `to` is the member's full address at their node
	// (name@their-host) — the peer's node checks it is theirs.
	mux.HandleFunc("POST /lp/admin/transfer-peer", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid      string `json:"gid"`
			PeerBase string `json:"peer_base"`
			From     string `json:"from"`
			To       string `json:"to"`
			Amount   int64  `json:"amount"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		a, err := group(in.Gid)
		if err != nil {
			return nil, err
		}
		id, err := a.StartTransfer(in.PeerBase, in.From+"@"+a.Host(), in.To, in.Amount, "")
		if err != nil {
			return nil, err
		}
		return map[string]string{"id": id}, nil
	}))
	// GET ?gid=: everything held for a decision (policies "manual"), one
	// list, told apart by kind: "contact" proposals (a new contact asking
	// to open) and "adjust" holds (a peer's reserve withdrawal asking to
	// be mirrored — the delta is in the PEER's currency, negative because
	// a withdrawal is the only adjust ever held).
	mux.HandleFunc("GET /lp/admin/proposals", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		n, err := nodeFor(r.FormValue("gid"))
		if err != nil {
			return nil, err
		}
		out := []map[string]any{}
		for _, p := range n.PendingProposals() {
			out = append(out, map[string]any{
				"kind":       "contact",
				"contact_id": p.ID, "from_base": p.FromBase, "proposer_seed": p.ProposerSeed,
				"note": p.Note, "received": p.Received,
			})
		}
		for _, adj := range n.PendingAdjusts() {
			out = append(out, map[string]any{
				"kind":      "adjust",
				"adjust_id": adj.ID, "contact_id": adj.ContactID, "from_base": adj.FromBase,
				"delta": adj.Delta, "memo": adj.Memo, "received": adj.Received,
			})
		}
		return out, nil
	}))
	// POST {gid?, contact_id} or {gid?, adjust_id}: approve a held
	// proposal (the node's configured manual seed is our side of the
	// pool) or a held adjust (it is mirrored, exactly as proposed).
	mux.HandleFunc("POST /lp/admin/proposals/approve", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid       string `json:"gid"`
			ContactID string `json:"contact_id"`
			AdjustID  string `json:"adjust_id"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := nodeFor(in.Gid)
		if err != nil {
			return nil, err
		}
		if in.AdjustID != "" {
			return map[string]bool{"ok": true}, n.ApproveAdjust(in.AdjustID)
		}
		return map[string]bool{"ok": true}, n.ApproveProposal(in.ContactID)
	}))
	// POST {gid?, contact_id|adjust_id, note?}: refuse a held proposal
	// or a held adjust.
	mux.HandleFunc("POST /lp/admin/proposals/refuse", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Gid       string `json:"gid"`
			ContactID string `json:"contact_id"`
			AdjustID  string `json:"adjust_id"`
			Note      string `json:"note"`
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := nodeFor(in.Gid)
		if err != nil {
			return nil, err
		}
		if in.AdjustID != "" {
			return map[string]bool{"ok": true}, n.RefuseAdjust(in.AdjustID, in.Note)
		}
		return map[string]bool{"ok": true}, n.RefuseProposal(in.ContactID, in.Note)
	}))
	// GET ?gid=: download the node's full snapshot — its exit insurance.
	// Restored under any base, this IS the node: ledger, keys, contacts.
	mux.HandleFunc("GET /lp/admin/export", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		n, err := nodeFor(r.FormValue("gid"))
		if err != nil {
			return nil, err
		}
		data, err := n.Snapshot()
		if err != nil {
			return nil, err
		}
		name := "node"
		if gid := r.FormValue("gid"); gid != "" {
			name = gid
		}
		w.Header().Set("Content-Disposition", "attachment; filename=\"lpnode-"+name+".json\"")
		return json.RawMessage(data), nil
	}))
	// GET ?from_gid=&to_gid=&amount=: what the payee would get for amount,
	// priced by the pool between the two groups right now (PROTOCOL §6.2).
	mux.HandleFunc("GET /lp/admin/quote", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		a, err := group(r.FormValue("from_gid"))
		if err != nil {
			return nil, err
		}
		cv, ok := a.ContactByPeer(h.Base(r.FormValue("to_gid")))
		if !ok || !cv.Active {
			return nil, fmt.Errorf("these groups aren't linked")
		}
		amount, err := strconv.ParseInt(r.FormValue("amount"), 10, 64)
		if err != nil {
			return nil, err
		}
		dst, err := conformance.PoolPrice(cv.MyReserveOfPeer, cv.PeerReserveOfMe, amount)
		if err != nil {
			return nil, err
		}
		// r_src: the payer-side reserve; amount/(r_src+amount) is how much
		// worse than the pot's current rate this payment gets (96p).
		return map[string]int64{"amount": amount, "dst": dst, "r_src": cv.MyReserveOfPeer, "r_dst": cv.PeerReserveOfMe}, nil
	}))
	// POST {gid, name?, currency?, symbol?}: rename the group, its currency or
	// its symbol (any member may: Kafumu checks that); kept in the registry.
	mux.HandleFunc("POST /lp/admin/rename", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ Gid, Name, Currency, Symbol string }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := group(in.Gid)
		if err != nil {
			return nil, err
		}
		in.Name, in.Currency, in.Symbol = clean(in.Name), clean(in.Currency), clean(in.Symbol)
		if len([]rune(in.Name)) > 60 || len([]rune(in.Currency)) > 30 || len([]rune(in.Symbol)) > 5 {
			return nil, fmt.Errorf("too long: name 60, currency 30, symbol 5 characters")
		}
		if in.Name == "" && in.Currency == "" && in.Symbol == "" {
			return nil, fmt.Errorf("nothing to rename")
		}
		if db != nil {
			k := groupKey(in.Gid)
			if _, err := db.RunInTransaction(r.Context(), func(tx *datastore.Transaction) error {
				var g lpGroup
				if err := tx.Get(k, &g); err != nil && err != datastore.ErrNoSuchEntity {
					return err
				}
				if in.Name != "" {
					g.Name = in.Name
				}
				if in.Currency != "" {
					g.Currency = in.Currency
				}
				if in.Symbol != "" {
					g.Symbol = in.Symbol
				}
				_, err := tx.Put(k, &g)
				return err
			}); err != nil {
				return nil, err
			}
		}
		n.SetIdentity(in.Name, in.Currency, in.Symbol)
		return map[string]bool{"ok": true}, nil
	}))
	// POST {gid, member, mode: destroy|redistribute|give|keep, to?}: leave a
	// group; the balance goes as chosen, then no more dividend.
	mux.HandleFunc("POST /lp/admin/leave", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ Gid, Member, Mode, To string }
		if err := body(r, &in); err != nil {
			return nil, err
		}
		n, err := group(in.Gid)
		if err != nil {
			return nil, err
		}
		defer markEmpty(r.Context(), db, in.Gid, n)
		return map[string]bool{"ok": true}, n.Leave(in.Member, in.Mode, in.To)
	}))
	// POST {from_gid, member, to_gid, to}: move to another group: the whole
	// balance through the pool to your account there, then leave. Waits for
	// the transfer to settle (in process: milliseconds); if it doesn't, you
	// stay a member with your balance.
	mux.HandleFunc("POST /lp/admin/move", auth(func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			FromGid string `json:"from_gid"`
			Member  string
			ToGid   string `json:"to_gid"`
			To      string
		}
		if err := body(r, &in); err != nil {
			return nil, err
		}
		a, err := group(in.FromGid)
		if err != nil {
			return nil, err
		}
		b, err := group(in.ToGid)
		if err != nil {
			return nil, err
		}
		if !b.MemberActive(in.To) {
			return nil, fmt.Errorf("no account %q in %s yet", in.To, in.ToGid)
		}
		moved := a.Balance(ledger.MemberPrefix + in.Member)
		if moved > 0 {
			id, err := a.StartTransfer(h.Base(in.ToGid), in.Member+"@"+a.Host(), in.To+"@"+b.Host(), moved, "")
			if err != nil {
				return nil, err
			}
			for end := time.Now().Add(20 * time.Second); a.TransferState(id) != "SETTLED"; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					return nil, fmt.Errorf("the move didn't settle (state %s); you're still a member", a.TransferState(id))
				}
			}
		}
		defer markEmpty(r.Context(), db, in.FromGid, a)
		defer markEmpty(r.Context(), db, in.ToGid, b)
		return map[string]int64{"moved": moved}, a.Leave(in.Member, lpnode.LeaveKeep, "")
	}))
	return mux
}

func nodeName(n *lpnode.Node) string {
	if n == nil {
		return ""
	}
	if nd, ok := n.IdentityDoc()["node"].(map[string]any); ok {
		if s, ok := nd["name"].(string); ok {
			return s
		}
	}
	return ""
}

// groupReads serves a group's public surface at /lp/g/<gid>/…: documents
// (identity, checkpoint, log per its transparency) by GET, as for any node —
// plus the one write the federation needs, POST …/lp/inbox, so an external
// node can push signed envelopes to the group. Everything else stays
// GET-only, and the inbox is the node's own signed-envelope surface: an
// unsigned or malformed POST gets the protocol's verdict, never a free pass.
func groupReads(h *Host) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/lp/g/")
		gid, path, _ := strings.Cut(rest, "/")
		n := h.Group(gid)
		if n == nil || (r.Method != http.MethodGet && !(r.Method == http.MethodPost && path == "lp/inbox")) {
			http.NotFound(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + path
		httpapi.Handler(n).ServeHTTP(w, r2)
	}
}

// clean trims a display text and drops control characters.
func clean(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, s))
}
