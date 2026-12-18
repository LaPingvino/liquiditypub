package main

import (
	"strconv"
	"testing"

	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/ledger"
)

// Weak links between two groups (manual policies, as in production):
// the pool is seeded weak on BOTH sides, the caps bind both ways, and
// each side's promotion lifts only its own cap.
func TestWeakLinkInternalCaps(t *testing.T) {
	h, adm, _ := serveHost(t, manualGroupCfg)
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	adm.ok("POST", "/lp/admin/group", `{"gid":"arnhem","name":"Arnhem"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"barreiro","member":"u0a1b2c3d4e5f6071"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"arnhem","member":"u2222222222222222"}`)
	if _, err := h.RunUD(); err != nil {
		t.Fatal(err)
	}
	adm.ok("POST", "/lp/admin/link-weak", `{"gid":"barreiro","peer_gid":"arnhem"}`)
	waitFor(t, "the weak link", func() bool {
		return h.Group("barreiro").ContactActive(h.Base("arnhem")) && h.Group("arnhem").ContactActive(h.Base("barreiro"))
	})
	// Both sides seeded 5 K$ and classified weak, caps in the listing.
	for _, gid := range []string{"barreiro", "arnhem"} {
		contacts := adm.okList("GET", "/lp/admin/contacts?gid="+gid)
		if len(contacts) != 1 || contacts[0]["weak"] != true || contacts[0]["promoted"] != false ||
			contacts[0]["weak_net_cap"] != float64(1_250_000) || contacts[0]["my_reserve_of_peer"] != float64(5_000_000) {
			t.Fatalf("%s contacts: %v", gid, contacts)
		}
	}
	pay := func(amount int64) map[string]any {
		return adm.ok("POST", "/lp/admin/transfer", `{"from_gid":"barreiro","from":"u0a1b2c3d4e5f6071","to_gid":"arnhem","to":"u2222222222222222","amount":`+itoa(amount)+`}`)
	}
	// A small payment fits the caps and settles (dst 98,039).
	tr := pay(100_000)
	waitFor(t, "small payment settled", func() bool {
		return adm.ok("GET", "/lp/admin/transfer?gid=barreiro&id="+tr["id"].(string), "")["state"] == "SETTLED"
	})
	av, _ := h.Group("arnhem").ContactByPeer(h.Base("barreiro"))
	if av.NetInflow != 98_039 || av.DistinctForeignPayers != 1 {
		t.Fatalf("arnhem weak state after one payment: %+v", av)
	}
	// A 0.6 K$ payment breaks the payer's per-payment cap (10% of 5 K$):
	// the transfer never starts — the admin call itself fails.
	if code, raw := adm.call("POST", "/lp/admin/transfer", `{"from_gid":"barreiro","from":"u0a1b2c3d4e5f6071","to_gid":"arnhem","to":"u2222222222222222","amount":600000}`); code != 400 {
		t.Fatalf("an over-cap payment started: %d %s", code, raw)
	}
	// Promoting the payer's side alone is not enough: the payee's
	// incoming cap refuses (dst 515,996 > 10% of its reserve).
	adm.ok("POST", "/lp/admin/promote", `{"gid":"barreiro","peer_base":"`+h.Base("arnhem")+`"}`)
	tr = pay(600_000)
	waitFor(t, "one-sided promotion still refused", func() bool {
		return adm.ok("GET", "/lp/admin/transfer?gid=barreiro&id="+tr["id"].(string), "")["state"] == "REJECTED"
	})
	// Both sides promoted: the same payment settles.
	adm.ok("POST", "/lp/admin/promote", `{"gid":"arnhem","peer_base":"`+h.Base("barreiro")+`"}`)
	tr = pay(600_000)
	waitFor(t, "promoted payment settled", func() bool {
		return adm.ok("GET", "/lp/admin/transfer?gid=barreiro&id="+tr["id"].(string), "")["state"] == "SETTLED"
	})
	contacts := adm.okList("GET", "/lp/admin/contacts?gid=barreiro")
	if contacts[0]["weak"] != false || contacts[0]["promoted"] != true {
		t.Fatalf("contacts after promotion: %v", contacts)
	}
}

// Pay without a link, internal: a one-off pool sized for the payment
// (seed 10 K$ for a 0.2 K$ payment), the payment settles, and the
// consent unlink closes the contact right after — the payee's group
// keeps exactly the dst as its residue.
func TestOneOffInternal(t *testing.T) {
	h, adm, _ := serveHost(t, manualGroupCfg)
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	adm.ok("POST", "/lp/admin/group", `{"gid":"arnhem","name":"Arnhem"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"barreiro","member":"u0a1b2c3d4e5f6071"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"arnhem","member":"u2222222222222222"}`)
	if _, err := h.RunUD(); err != nil {
		t.Fatal(err)
	}
	balBefore := adm.ok("GET", "/lp/admin/balance?gid=arnhem&member=u2222222222222222", "")["balance"].(float64)
	adm.ok("POST", "/lp/admin/link-weak", `{"gid":"barreiro","peer_gid":"arnhem","seed":10000000}`)
	waitFor(t, "the one-off pool", func() bool {
		return h.Group("barreiro").ContactActive(h.Base("arnhem")) && h.Group("arnhem").ContactActive(h.Base("barreiro"))
	})
	tr := adm.ok("POST", "/lp/admin/transfer", `{"from_gid":"barreiro","from":"u0a1b2c3d4e5f6071","to_gid":"arnhem","to":"u2222222222222222","amount":200000}`)
	waitFor(t, "the one-off payment settled", func() bool {
		return adm.ok("GET", "/lp/admin/transfer?gid=barreiro&id="+tr["id"].(string), "")["state"] == "SETTLED"
	})
	const dst = 196_078 // floor(10 K$ x 0.2 K$ / 10.2 K$)
	if got := adm.ok("GET", "/lp/admin/balance?gid=arnhem&member=u2222222222222222", "")["balance"].(float64) - balBefore; got != dst {
		t.Fatalf("the payee received %v, want dst %d", got, dst)
	}
	av, _ := h.Group("arnhem").ContactByPeer(h.Base("barreiro"))
	if av.NetInflow != dst {
		t.Fatalf("the residue (net inflow) = %d, want %d", av.NetInflow, dst)
	}
	// The moment it settles, the link closes with reserve return.
	adm.ok("POST", "/lp/admin/unlink-return", `{"gid":"barreiro","peer_base":"`+h.Base("arnhem")+`"}`)
	waitFor(t, "the one-off contact closed", func() bool {
		a, _ := h.Group("barreiro").ContactByPeer(h.Base("arnhem"))
		b, _ := h.Group("arnhem").ContactByPeer(h.Base("barreiro"))
		return a.Closed && b.Closed && a.MyReserveOfPeer == 0 && b.MyReserveOfPeer == 0
	})
}

// Pay without a link, external: the same cycle against a standalone
// node over real HTTP — link-weak at the sized seed, transfer-peer,
// unlink-return; the outside member keeps exactly the dst.
func TestOneOffExternal(t *testing.T) {
	h, adm, _ := serveHost(t, groupCfg)
	ext, extBase := serveExternal(t, lpnode.Config{
		Name: "Elsewhere", CurrencyName: "Far", CurrencySymbol: "F",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 10_000_000,
		Members:        []lpnode.MemberConfig{{Name: "bob", Grant: 0}},
	})
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"barreiro","member":"u0a1b2c3d4e5f6071"}`)
	if _, err := h.RunUD(); err != nil {
		t.Fatal(err)
	}
	adm.ok("POST", "/lp/admin/link-weak", `{"gid":"barreiro","peer_base":"`+extBase+`","seed":10000000}`)
	gbase := h.Base("barreiro")
	waitFor(t, "the external one-off pool", func() bool {
		return h.Group("barreiro").ContactActive(extBase) && ext.ContactActive(gbase)
	})
	extHost := extBase[len("http://"):]
	tr := adm.ok("POST", "/lp/admin/transfer-peer", `{"gid":"barreiro","peer_base":"`+extBase+`","from":"u0a1b2c3d4e5f6071","to":"bob@`+extHost+`","amount":200000}`)
	waitFor(t, "the external one-off payment settled", func() bool {
		return adm.ok("GET", "/lp/admin/transfer?gid=barreiro&id="+tr["id"].(string), "")["state"] == "SETTLED"
	})
	const dst = 196_078
	if got := ext.Balance(ledger.MemberPrefix + "bob"); got != dst {
		t.Fatalf("bob holds %d, want dst %d", got, dst)
	}
	adm.ok("POST", "/lp/admin/unlink-return", `{"gid":"barreiro","peer_base":"`+extBase+`"}`)
	waitFor(t, "the external one-off contact closed", func() bool {
		a, _ := h.Group("barreiro").ContactByPeer(extBase)
		b, _ := ext.ContactByPeer(gbase)
		return a.Closed && b.Closed
	})
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
