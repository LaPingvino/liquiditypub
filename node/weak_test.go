package lpnode_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LaPingvino/liquiditypub/conformance"
	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/store"
)

// Weak links (PROTOCOL §6.2 note): a contact seeded at or below the
// node's WeakSeedThreshold carries a per-payment cap (10% of the
// reserve) and a lifetime net-inflow cap (25% of the seed) until
// promoted. The caps are local policy: each side classifies and
// enforces its own. These tests pin the numbers the design probe
// produced (probe: weaklink-paywithoutlink-design-probe).

// weakPair builds two nodes whose contact will be seeded seedA/seedB,
// with per-node weak thresholds (0 = the 5 K$ default). A has two
// members (alice, ann) so distinct-payer counting can be exercised;
// B has bob.
func weakPair(t *testing.T, seedA, seedB, threshA, threshB int64) (a, b *lpnode.Node, baseA, baseB string) {
	t.Helper()
	baseA, baseB = "https://riverside.example", "https://hilltop.example"
	var err error
	a, err = lpnode.NewNode(lpnode.Config{
		Base: baseA, Name: "Riverside", CurrencyName: "River", CurrencySymbol: "R",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: seedA, WeakSeedThreshold: threshA,
		Members: []lpnode.MemberConfig{
			{Name: "alice", Grant: 100_000_000},
			{Name: "ann", Grant: 100_000_000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err = lpnode.NewNode(lpnode.Config{
		Base: baseB, Name: "Hilltop", CurrencyName: "Hill", CurrencySymbol: "H",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: seedB, WeakSeedThreshold: threshB,
		Members: []lpnode.MemberConfig{{Name: "bob", Grant: 100_000_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	shared := &bus{byBase: map[string]*lpnode.Node{baseA: a, baseB: b}}
	a.SetSender(shared)
	b.SetSender(shared)
	a.Start()
	b.Start()
	if _, err := a.OpenContact(baseB, seedA, "weak probe"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return a.ContactActive(baseB) && b.ContactActive(baseA) })
	return
}

func weakPay(t *testing.T, from *lpnode.Node, peerBase, fromM, toM string, src int64) string {
	t.Helper()
	tid, err := from.StartTransfer(peerBase, fromM, toM, src, "weak probe")
	if err != nil {
		t.Fatalf("pay %d: %v", src, err)
	}
	waitFor(t, 2*time.Second, func() bool { return from.TransferState(tid) == "SETTLED" })
	return tid
}

// A weak contact shows as weak in the view, with its caps; a full-size
// contact does not.
func TestWeakClassificationView(t *testing.T) {
	a, b, baseA, baseB := weakPair(t, 5_000_000, 5_000_000, 0, 0)
	va, _ := a.ContactByPeer(baseB)
	vb, _ := b.ContactByPeer(baseA)
	for _, v := range []lpnode.ContactView{va, vb} {
		if !v.Weak || v.Promoted {
			t.Fatalf("5 K$ contact not weak: %+v", v)
		}
		if v.WeakNetCap != 1_250_000 {
			t.Fatalf("net cap = %d, want 1,250,000 (25%% of 5 K$)", v.WeakNetCap)
		}
		if v.WeakPayCap != 500_000 {
			t.Fatalf("pay cap = %d, want 500,000 (10%% of the reserve)", v.WeakPayCap)
		}
		if v.NetInflow != 0 || v.DistinctForeignPayers != 0 {
			t.Fatalf("fresh contact: net %d, payers %d", v.NetInflow, v.DistinctForeignPayers)
		}
	}
	// The twoNodes pair is seeded 500 K$ a side: not weak.
	a2, b2, baseA2, baseB2 := twoNodes(t)
	_ = baseA2
	v2, _ := a2.ContactByPeer(baseB2)
	_ = b2
	if _, err := a2.OpenContact(baseB2, 500_000_000, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return a2.ContactActive(baseB2) })
	v2, _ = a2.ContactByPeer(baseB2)
	if v2.Weak {
		t.Fatalf("500 K$ contact classified weak: %+v", v2)
	}
}

// Per-payment cap, payer side: a payment over 10% of the reserve never
// leaves this node.
func TestWeakPerPaymentCapOutgoing(t *testing.T) {
	a, b, _, baseB := weakPair(t, 5_000_000, 5_000_000, 0, 0)
	_ = b
	if _, err := a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), 1_000_000, "too big"); err == nil ||
		!strings.Contains(err.Error(), "weak-cap") {
		t.Fatalf("1 K$ on a 5 K$ weak link: err = %v, want a weak-cap refusal", err)
	}
	// A payment under the cap goes through: 0.4 K$ -> dst 370,370.
	weakPay(t, a, baseB, "alice@"+a.Host(), "bob@"+b.Host(), 400_000)
	vb, _ := b.ContactByPeer("https://riverside.example")
	if vb.NetInflow != 370_370 {
		t.Fatalf("net inflow = %d, want 370,370", vb.NetInflow)
	}
}

// Per-payment cap, payee side: the payer is NOT weak (its threshold is
// set so nothing classifies), so its 1 K$ proposal leaves — and the
// weak payee refuses it with a transfer.reject: the payer's transfer
// lands in REJECTED and nothing moves.
func TestWeakPerPaymentCapIncoming(t *testing.T) {
	a, b, baseA, baseB := weakPair(t, 5_000_000, 5_000_000, 1, 0)
	va, _ := a.ContactByPeer(baseB)
	if va.Weak {
		t.Fatal("the payer side should not be weak in this test")
	}
	tid, err := a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), 1_000_000, "too big for them")
	if err != nil {
		t.Fatalf("the payer is not weak; its proposal should leave: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return a.TransferState(tid) == "REJECTED" })
	vb, _ := b.ContactByPeer(baseA)
	if vb.NetInflow != 0 || vb.MyReserveOfPeer != 5_000_000 || vb.DistinctForeignPayers != 0 {
		t.Fatalf("a refused payment moved something: %+v", vb)
	}
}

// Lifetime net-inflow cap: the probe's 3×1 K$ scenario, scaled to
// payments under the per-payment cap so the NET cap is the one that
// bites. On a 5 K$ seed, three 0.5 K$ payments net the payee
// 454,545 + 378,787 + 320,512 = 1,153,844 of the 1,250,000 cap; a
// fourth (dst 274,725) would take it to 1,428,569 and is refused.
// A reverse payment earns headroom back, and then a payment fits again.
func TestWeakNetFlowCap(t *testing.T) {
	a, b, baseA, baseB := weakPair(t, 5_000_000, 5_000_000, 0, 0)
	payIn := func() (tid string, dst int64) {
		vb, _ := b.ContactByPeer(baseA)
		dst, err := conformance.PoolPrice(vb.PeerReserveOfMe, vb.MyReserveOfPeer, 500_000)
		if err != nil {
			t.Fatal(err)
		}
		tid, err = a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), 500_000, "weak probe")
		if err != nil {
			t.Fatal(err)
		}
		return tid, dst
	}
	wantDst := []int64{454_545, 378_787, 320_512}
	for i, want := range wantDst {
		tid, dst := payIn()
		if dst != want {
			t.Fatalf("payment %d: dst = %d, want %d", i+1, dst, want)
		}
		waitFor(t, 2*time.Second, func() bool { return a.TransferState(tid) == "SETTLED" })
	}
	vb, _ := b.ContactByPeer(baseA)
	if vb.NetInflow != 1_153_844 {
		t.Fatalf("net inflow after three payments = %d, want 1,153,844", vb.NetInflow)
	}
	// The fourth payment is priced fine (274,725, under the per-payment
	// cap) but would break the net cap: refused, nothing moves.
	tid, dst := payIn()
	if dst != 274_725 {
		t.Fatalf("fourth dst = %d, want 274,725", dst)
	}
	waitFor(t, 2*time.Second, func() bool { return a.TransferState(tid) == "REJECTED" })
	vb, _ = b.ContactByPeer(baseA)
	if vb.NetInflow != 1_153_844 {
		t.Fatalf("a refused payment moved the net inflow: %d", vb.NetInflow)
	}
	// Reverse flow earns headroom: bob pays 0.3 K$ back (net 853,844),
	// and the same 0.5 K$ payment now fits under the cap and settles.
	weakPay(t, b, baseA, "bob@"+b.Host(), "alice@"+a.Host(), 300_000)
	vb, _ = b.ContactByPeer(baseA)
	if vb.NetInflow != 853_844 {
		t.Fatalf("net inflow after the reverse payment = %d, want 853,844", vb.NetInflow)
	}
	tid, _ = payIn()
	waitFor(t, 2*time.Second, func() bool { return a.TransferState(tid) == "SETTLED" })
	vb, _ = b.ContactByPeer(baseA)
	if vb.NetInflow != 853_844+317_485 {
		t.Fatalf("net inflow after the earned-headroom payment = %d, want 1,171,329", vb.NetInflow)
	}
}

// Distinct foreign payers: two members paying count as two; the same
// member paying twice still counts as one.
func TestWeakDistinctForeignPayers(t *testing.T) {
	a, b, baseA, baseB := weakPair(t, 5_000_000, 5_000_000, 0, 0)
	weakPay(t, a, baseB, "alice@"+a.Host(), "bob@"+b.Host(), 100_000)
	weakPay(t, a, baseB, "ann@"+a.Host(), "bob@"+b.Host(), 100_000)
	weakPay(t, a, baseB, "alice@"+a.Host(), "bob@"+b.Host(), 100_000)
	vb, _ := b.ContactByPeer(baseA)
	if vb.DistinctForeignPayers != 2 {
		t.Fatalf("distinct payers = %d, want 2 (alice, ann; alice twice is one)", vb.DistinctForeignPayers)
	}
}

// Promotion lifts the caps — on the side that promotes. Until the
// payee promotes too, its incoming cap still refuses; after both
// promote, the same 1 K$ payment settles.
func TestWeakPromotionLiftsCaps(t *testing.T) {
	a, b, baseA, baseB := weakPair(t, 5_000_000, 5_000_000, 0, 0)
	if _, err := a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), 1_000_000, "big"); err == nil {
		t.Fatal("a capped payment left the payer")
	}
	if err := a.PromoteContact(baseB); err != nil {
		t.Fatal(err)
	}
	tid, err := a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), 1_000_000, "big")
	if err != nil {
		t.Fatalf("after the payer promoted, its proposal should leave: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return a.TransferState(tid) == "REJECTED" }) // the payee's cap still binds
	if err := b.PromoteContact(baseA); err != nil {
		t.Fatal(err)
	}
	weakPay(t, a, baseB, "alice@"+a.Host(), "bob@"+b.Host(), 1_000_000)
	va, _ := a.ContactByPeer(baseB)
	vb, _ := b.ContactByPeer(baseA)
	if !va.Promoted || va.Weak || !vb.Promoted || vb.Weak {
		t.Fatalf("promoted views: %+v / %+v", va, vb)
	}
	if err := a.PromoteContact("https://nowhere.example"); err == nil {
		t.Fatal("promoting a contact that does not exist went through")
	}
}

// The weak bookkeeping is persisted: a payee restarted from its store
// still shows the net inflow and payer count it had, and the cap keeps
// biting from there.
func TestWeakCapsSurviveRestore(t *testing.T) {
	baseA, baseB := "https://riverside.example", "https://hilltop.example"
	cfgB := lpnode.Config{
		Base: baseB, Name: "Hilltop", CurrencyName: "Hill", CurrencySymbol: "H",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 5_000_000,
		Members:        []lpnode.MemberConfig{{Name: "bob", Grant: 100_000_000}},
	}
	st := store.NewFile(filepath.Join(t.TempDir(), "b.json"))
	b, err := lpnode.Restore(cfgB, st)
	if err != nil {
		t.Fatal(err)
	}
	a, err := lpnode.NewNode(lpnode.Config{
		Base: baseA, Name: "Riverside", CurrencyName: "River", CurrencySymbol: "R",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 5_000_000,
		Members: []lpnode.MemberConfig{
			{Name: "alice", Grant: 100_000_000},
			{Name: "ann", Grant: 100_000_000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	shared := &bus{byBase: map[string]*lpnode.Node{baseA: a, baseB: b}}
	a.SetSender(shared)
	b.SetSender(shared)
	a.Start()
	b.Start()
	if _, err := a.OpenContact(baseB, 5_000_000, "weak probe"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return a.ContactActive(baseB) && b.ContactActive(baseA) })
	weakPay(t, a, baseB, "alice@"+a.Host(), "bob@"+b.Host(), 500_000)

	// Restart the payee from its store and rewire the bus to it.
	b2, err := lpnode.Restore(cfgB, st)
	if err != nil {
		t.Fatal(err)
	}
	shared.byBase[baseB] = b2
	b2.SetSender(shared)
	b2.Start()
	vb, _ := b2.ContactByPeer(baseA)
	if !vb.Weak || vb.NetInflow != 454_545 || vb.DistinctForeignPayers != 1 {
		t.Fatalf("restored weak state: %+v", vb)
	}
	// And the accounting continues from the restored counters.
	weakPay(t, a, baseB, "ann@"+a.Host(), "bob@"+b2.Host(), 500_000)
	vb, _ = b2.ContactByPeer(baseA)
	if vb.NetInflow != 833_332 || vb.DistinctForeignPayers != 2 {
		t.Fatalf("weak state after restore + one more payment: %+v", vb)
	}
}
