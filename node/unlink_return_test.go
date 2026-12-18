package lpnode_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/LaPingvino/liquiditypub/conformance"
	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/ledger"
	"github.com/LaPingvino/liquiditypub/node/store"
)

// Consent unlink (UnlinkWithReturn) + the adjust policy, shipped from the
// design probe of 2026-12-18: the probe's scenarios, as real tests, with
// the probe's exact numbers asserted.

// adjustPair builds two bus-wired nodes with caller configs on both sides.
func adjustPair(t *testing.T, aCfg, bCfg lpnode.Config) (a, b *lpnode.Node, baseA, baseB string) {
	t.Helper()
	baseA, baseB = "https://riverside.example", "https://hilltop.example"
	aCfg.Base, bCfg.Base = baseA, baseB
	if aCfg.Name == "" {
		aCfg.Name = "Riverside"
	}
	if bCfg.Name == "" {
		bCfg.Name = "Hilltop"
	}
	aCfg.CurrencyName, aCfg.CurrencySymbol = "River", "R"
	bCfg.CurrencyName, bCfg.CurrencySymbol = "Hill", "H"
	for _, c := range []*lpnode.Config{&aCfg, &bCfg} {
		c.CPeriodPpm, c.UDPeriod, c.GenesisUD = 274, "P1D", 1_000_000
	}
	aCfg.Members = []lpnode.MemberConfig{{Name: "alice", Grant: 100_000_000}}
	bCfg.Members = []lpnode.MemberConfig{{Name: "bob", Grant: 100_000_000}}
	var err error
	if a, err = lpnode.NewNode(aCfg); err != nil {
		t.Fatal(err)
	}
	if b, err = lpnode.NewNode(bCfg); err != nil {
		t.Fatal(err)
	}
	shared := &bus{byBase: map[string]*lpnode.Node{baseA: a, baseB: b}}
	a.SetSender(shared)
	b.SetSender(shared)
	a.Start()
	b.Start()
	return
}

func linkPair(t *testing.T, a, b *lpnode.Node, baseA, baseB string) {
	t.Helper()
	if _, err := a.OpenContact(baseB, 500_000_000, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return a.ContactActive(baseB) && b.ContactActive(baseA) })
}

func closedBoth(a, b *lpnode.Node, baseA, baseB string) func() bool {
	return func() bool {
		av, _ := a.ContactByPeer(baseB)
		bv, _ := b.ContactByPeer(baseA)
		return av.Closed && bv.Closed
	}
}

// The probe's scenario 1, asserted exactly: after a 100M trade on
// 500M/500M seeds, the consent unlink recovers the CURRENT reserves
// (600M / 416,666,667) into the treasuries, zeroes the wallets, keeps the
// channel roots identical and the members' balances untouched.
func TestUnlinkWithReturnAfterTrade(t *testing.T) {
	a, b, baseA, baseB := twoNodes(t)
	linkPair(t, a, b, baseA, baseB)

	src := int64(100_000_000)
	dst, err := conformance.PoolPrice(500_000_000, 500_000_000, src)
	if err != nil {
		t.Fatal(err)
	}
	if dst != 83_333_333 {
		t.Fatalf("pool price = %d, want the probe's 83333333", dst)
	}
	tid, err := a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), src, "trade")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return a.TransferState(tid) == "SETTLED" && b.TransferState(tid) == "SETTLED" })

	if err := a.UnlinkWithReturn(baseB, "done trading"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, closedBoth(a, b, baseA, baseB))

	av, _ := a.ContactByPeer(baseB)
	bv, _ := b.ContactByPeer(baseA)
	if av.MyReserveOfPeer != 0 || av.PeerReserveOfMe != 0 || bv.MyReserveOfPeer != 0 || bv.PeerReserveOfMe != 0 {
		t.Fatalf("reserves after return: A %d/%d B %d/%d, want all zero",
			av.MyReserveOfPeer, av.PeerReserveOfMe, bv.MyReserveOfPeer, bv.PeerReserveOfMe)
	}
	if av.ChannelRoot != bv.ChannelRoot {
		t.Fatalf("channel roots diverged: %s vs %s", av.ChannelRoot, bv.ChannelRoot)
	}
	if got := a.Balance(ledger.AcctTreasury); got != 600_000_000 {
		t.Fatalf("A treasury = %d, want 600M recovered", got)
	}
	if got := b.Balance(ledger.AcctTreasury); got != 416_666_667 {
		t.Fatalf("B treasury = %d, want 416666667 recovered", got)
	}
	if got := a.Balance(ledger.NodeWalletPrefix + b.PeerToken()); got != 0 {
		t.Fatalf("A node wallet = %d, want 0", got)
	}
	if got := b.Balance(ledger.NodeWalletPrefix + a.PeerToken()); got != 0 {
		t.Fatalf("B node wallet = %d, want 0", got)
	}
	// The trade itself is untouched by the return: alice spent her grant,
	// bob keeps what he received.
	if got := a.Balance(ledger.MemberPrefix + "alice"); got != 0 {
		t.Fatalf("alice = %d, want 0", got)
	}
	if got := b.Balance(ledger.MemberPrefix + "bob"); got != 183_333_333 {
		t.Fatalf("bob = %d, want 183333333", got)
	}
	// And the contact is really over: no transfers, no adjusts.
	if _, err := a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), 1, "x"); err == nil {
		t.Fatal("a transfer crossed a returned-and-closed contact")
	}
	if _, err := a.AdjustReserve(baseB, -1, "x"); err == nil {
		t.Fatal("an adjust crossed a returned-and-closed contact")
	}
}

// Both nodes run a MANUAL adjust policy: the closing still completes
// with no operator approval anywhere — the drains belong to a closing
// both nodes entered, so they are pre-approved. Consent was the closing.
func TestUnlinkWithReturnUnderManualAdjustPolicy(t *testing.T) {
	a, b, baseA, baseB := adjustPair(t,
		lpnode.Config{AutoAcceptSeed: 500_000_000, AdjustPolicy: "manual"},
		lpnode.Config{AutoAcceptSeed: 500_000_000, AdjustPolicy: "manual"})
	linkPair(t, a, b, baseA, baseB)
	if err := a.UnlinkWithReturn(baseB, "mutual"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, closedBoth(a, b, baseA, baseB))
	if n := len(a.PendingAdjusts()) + len(b.PendingAdjusts()); n != 0 {
		t.Fatalf("%d adjusts were held during a consented closing", n)
	}
	av, _ := a.ContactByPeer(baseB)
	if av.MyReserveOfPeer != 0 || av.PeerReserveOfMe != 0 {
		t.Fatalf("reserves = %d/%d, want zero", av.MyReserveOfPeer, av.PeerReserveOfMe)
	}
	if got := a.Balance(ledger.AcctTreasury); got != 500_000_000 {
		t.Fatalf("A treasury = %d, want the 500M seed back", got)
	}
	if got := b.Balance(ledger.AcctTreasury); got != 500_000_000 {
		t.Fatalf("B treasury = %d, want the 500M seed back", got)
	}
}

// PROBLEM 1 from the probe, fixed: a foreign drain (no closing agreed) is
// HELD under a manual policy — the mirror does not move until the operator
// approves; a refusal leaves everything intact and releases the proposer.
func TestForeignDrainHeldUnderManual(t *testing.T) {
	a, b, baseA, baseB := adjustPair(t,
		lpnode.Config{AutoAcceptSeed: 500_000_000},
		lpnode.Config{AutoAcceptSeed: 500_000_000, AdjustPolicy: "manual"})
	linkPair(t, a, b, baseA, baseB)

	if _, err := a.AdjustReserve(baseB, -200_000_000, "taking some back"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(b.PendingAdjusts()) == 1 })
	h := b.PendingAdjusts()[0]
	if h.Delta != -200_000_000 || h.FromBase != baseA {
		t.Fatalf("held adjust = %+v", h)
	}
	if bv, _ := b.ContactByPeer(baseA); bv.PeerReserveOfMe != 500_000_000 {
		t.Fatalf("the mirror moved while held: %d", bv.PeerReserveOfMe)
	}
	if av, _ := a.ContactByPeer(baseB); !av.Busy || av.MyReserveOfPeer != 500_000_000 {
		t.Fatalf("proposer side moved while held: %+v", av)
	}
	// Refusal: nothing booked anywhere, and the proposer's pending op is
	// released by the typed error (it must not wedge the contact busy).
	if err := b.RefuseAdjust(h.ID, "not today"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool {
		av, _ := a.ContactByPeer(baseB)
		return !av.Busy
	})
	if av, _ := a.ContactByPeer(baseB); av.MyReserveOfPeer != 500_000_000 {
		t.Fatalf("reserve after refusal = %d, want 500M intact", av.MyReserveOfPeer)
	}
	if len(b.PendingAdjusts()) != 0 {
		t.Fatal("the refused adjust is still held")
	}
	if err := b.RefuseAdjust(h.ID, "again"); err == nil {
		t.Fatal("a second refusal of the same adjust should fail")
	}

	// A full foreign drain, approved this time: the mirror follows, the
	// proposer's ledger follows on the accept. The contact itself stays
	// open — approval made the return mutual, it did not close anything.
	if _, err := a.AdjustReserve(baseB, -500_000_000, "all of it"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(b.PendingAdjusts()) == 1 })
	if err := b.ApproveAdjust(b.PendingAdjusts()[0].ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool {
		av, _ := a.ContactByPeer(baseB)
		bv, _ := b.ContactByPeer(baseA)
		return av.MyReserveOfPeer == 0 && bv.PeerReserveOfMe == 0 && !av.Busy
	})
	if !a.ContactActive(baseB) {
		t.Fatal("an approved foreign drain closed the contact — it must not")
	}
	// Top-ups are not withdrawals: never held, even under manual.
	if _, err := a.AdjustReserve(baseB, 50_000_000, "top-up"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool {
		av, _ := a.ContactByPeer(baseB)
		return av.MyReserveOfPeer == 50_000_000 && !av.Busy
	})
	if len(b.PendingAdjusts()) != 0 {
		t.Fatal("a top-up was held under a manual adjust policy")
	}
}

// (blackhole, the sender that swallows every delivery, is defined in
// integration_test.go.)

// A closing whose drain is never answered stays ClosingWithReturn — not
// closed, not wedged — and the plain unlink remains reachable as the
// escape hatch (it abandons our unanswered adjust and closes).
func TestStuckClosingEscapeHatch(t *testing.T) {
	a, b, baseA, baseB := adjustPair(t,
		lpnode.Config{AutoAcceptSeed: 500_000_000},
		lpnode.Config{AutoAcceptSeed: 500_000_000})
	linkPair(t, a, b, baseA, baseB)
	a.SetSender(blackhole{})
	if err := a.UnlinkWithReturn(baseB, "into the void"); err != nil {
		t.Fatal(err)
	}
	av, _ := a.ContactByPeer(baseB)
	if !av.ClosingWithReturn || av.Closed || !av.Busy {
		t.Fatalf("mid-closing view = %+v, want closing, open, drain in flight", av)
	}
	if err := a.UnlinkContact(baseB, "giving up on the return"); err != nil {
		t.Fatalf("the escape hatch refused: %v", err)
	}
	av, _ = a.ContactByPeer(baseB)
	if !av.Closed || av.Busy {
		t.Fatalf("after the escape: %+v, want closed and idle", av)
	}
}

// A closing contact takes no new transfers (PROBLEM 3 from the probe: the
// state is explicit, not an empty-pool surprise later). Set up lopsided —
// our side already drained by a plain adjust, so the closing itself has
// nothing in flight — and the gate is the closing state itself.
func TestClosingContactRefusesTransfers(t *testing.T) {
	a, b, baseA, baseB := adjustPair(t,
		lpnode.Config{AutoAcceptSeed: 500_000_000},
		lpnode.Config{AutoAcceptSeed: 500_000_000})
	linkPair(t, a, b, baseA, baseB)
	if _, err := a.AdjustReserve(baseB, -500_000_000, "drain our side first"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool {
		av, _ := a.ContactByPeer(baseB)
		return av.MyReserveOfPeer == 0 && !av.Busy
	})
	a.SetSender(blackhole{}) // the close never lands; we stay closing
	if err := a.UnlinkWithReturn(baseB, "now close"); err != nil {
		t.Fatal(err)
	}
	av, _ := a.ContactByPeer(baseB)
	if !av.ClosingWithReturn || av.Closed || av.Busy {
		t.Fatalf("closing view = %+v, want closing, open, idle", av)
	}
	if _, err := a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), 1_000_000, "x"); err == nil {
		t.Fatal("a transfer started on a closing contact")
	}
}

// UnlinkWithReturn refuses while a transfer is in flight, in the same
// style as UnlinkContact.
func TestUnlinkWithReturnRefusesBusy(t *testing.T) {
	a, b, baseA, baseB := adjustPair(t,
		lpnode.Config{AutoAcceptSeed: 500_000_000},
		lpnode.Config{AutoAcceptSeed: 500_000_000})
	linkPair(t, a, b, baseA, baseB)
	a.SetSender(blackhole{})
	if _, err := a.StartTransfer(baseB, "alice@"+a.Host(), "bob@"+b.Host(), 1_000_000, "stuck"); err != nil {
		t.Fatal(err)
	}
	if err := a.UnlinkWithReturn(baseB, "too soon"); err == nil {
		t.Fatal("unlink-with-return started over an in-flight transfer")
	}
}

// The closing state is persisted: a node restarted mid-flow still knows
// it is closing, and calling UnlinkWithReturn again resumes the flow to
// completion once the peer is reachable.
func TestClosingWithReturnSurvivesRestore(t *testing.T) {
	baseA, baseB := "https://riverside.example", "https://hilltop.example"
	cfgA := lpnode.Config{
		Base: baseA, Name: "Riverside", CurrencyName: "River", CurrencySymbol: "R",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 500_000_000,
		Members:        []lpnode.MemberConfig{{Name: "alice", Grant: 100_000_000}},
	}
	st := store.NewFile(filepath.Join(t.TempDir(), "a.json"))
	a, err := lpnode.Restore(cfgA, st)
	if err != nil {
		t.Fatal(err)
	}
	b, err := lpnode.NewNode(lpnode.Config{
		Base: baseB, Name: "Hilltop", CurrencyName: "Hill", CurrencySymbol: "H",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 500_000_000,
		Members:        []lpnode.MemberConfig{{Name: "bob", Grant: 100_000_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	shared := &bus{byBase: map[string]*lpnode.Node{baseA: a, baseB: b}}
	a.SetSender(shared)
	b.SetSender(shared)
	a.Start()
	b.Start()
	linkPair(t, a, b, baseA, baseB)

	// Start the closing with the peer unreachable, then restart A.
	a.SetSender(blackhole{})
	if err := a.UnlinkWithReturn(baseB, "restart mid-flow"); err != nil {
		t.Fatal(err)
	}
	a2, err := lpnode.Restore(cfgA, st)
	if err != nil {
		t.Fatal(err)
	}
	av, ok := a2.ContactByPeer(baseB)
	if !ok || !av.ClosingWithReturn || av.Closed {
		t.Fatalf("restored view = %+v, want a closing, unclosed contact", av)
	}
	if av.MyReserveOfPeer != 500_000_000 {
		t.Fatalf("restored reserve = %d, want the 500M still committed", av.MyReserveOfPeer)
	}
	// Resume: the restored node's outbox still holds the drain and the
	// close (the push cursor is in-memory), so rewiring the transport
	// re-delivers them in order and the closing completes on its own —
	// the node's ordinary durability story, no special resume path.
	shared.byBase[baseA] = a2
	a2.SetSender(shared)
	a2.Start()
	waitFor(t, 3*time.Second, closedBoth(a2, b, baseA, baseB))
	if got := a2.Balance(ledger.AcctTreasury); got != 500_000_000 {
		t.Fatalf("A treasury after resume = %d, want 500M", got)
	}
	if got := b.Balance(ledger.AcctTreasury); got != 500_000_000 {
		t.Fatalf("B treasury after resume = %d, want 500M", got)
	}
}

// The probe's scenario 4, unchanged: the plain close still freezes first
// and blocks any later return — which is exactly why the combined
// operation exists.
func TestPlainCloseStillBlocksReturn(t *testing.T) {
	a, b, baseA, baseB := twoNodes(t)
	linkPair(t, a, b, baseA, baseB)
	if err := a.UnlinkContact(baseB, "plain close"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AdjustReserve(baseB, -100_000_000, "too late"); err == nil {
		t.Fatal("an adjust crossed a plainly closed contact")
	}
	waitFor(t, 3*time.Second, func() bool {
		bv, _ := b.ContactByPeer(baseA)
		return bv.Closed
	})
}
