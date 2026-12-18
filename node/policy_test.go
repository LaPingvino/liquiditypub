package lpnode_test

import (
	"path/filepath"
	"testing"
	"time"

	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/store"
)

// policyPair builds two bus-wired nodes; b's config is the caller's.
func policyPair(t *testing.T, bCfg lpnode.Config) (a, b *lpnode.Node, baseA, baseB string) {
	t.Helper()
	baseA, baseB = "https://riverside.example", "https://hilltop.example"
	var err error
	a, err = lpnode.NewNode(lpnode.Config{
		Base: baseA, Name: "Riverside", CurrencyName: "River", CurrencySymbol: "R",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 500_000_000,
		Members:        []lpnode.MemberConfig{{Name: "alice", Grant: 100_000_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	bCfg.Base = baseB
	if bCfg.Name == "" {
		bCfg.Name = "Hilltop"
	}
	bCfg.CurrencyName, bCfg.CurrencySymbol = "Hill", "H"
	bCfg.CPeriodPpm, bCfg.UDPeriod, bCfg.GenesisUD = 274, "P1D", 1_000_000
	bCfg.Members = []lpnode.MemberConfig{{Name: "bob", Grant: 100_000_000}}
	b, err = lpnode.NewNode(bCfg)
	if err != nil {
		t.Fatal(err)
	}
	shared := &bus{byBase: map[string]*lpnode.Node{baseA: a, baseB: b}}
	a.SetSender(shared)
	b.SetSender(shared)
	a.Start()
	b.Start()
	return
}

func TestManualProposalHeldThenApproved(t *testing.T) {
	a, b, baseA, baseB := policyPair(t, lpnode.Config{
		ContactPolicy: "manual", ManualSeed: 400_000_000, AutoAcceptSeed: 500_000_000,
	})
	id, err := a.OpenContact(baseB, 500_000_000, "held for a human")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(b.PendingProposals()) == 1 })
	p := b.PendingProposals()[0]
	if p.ID != id || p.FromBase != baseA || p.ProposerSeed != 500_000_000 || p.Note != "held for a human" {
		t.Fatalf("pending proposal = %+v", p)
	}
	// Held means held: no contact, no seed leg booked on either side.
	if b.ContactActive(baseA) || a.ContactActive(baseB) {
		t.Fatal("contact active before approval")
	}
	if bal := b.Balance("node:" + a.PeerToken()); bal != 0 {
		t.Fatalf("responder seed leg booked while held: balance %d", bal)
	}
	if err := b.ApproveProposal(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return a.ContactActive(baseB) && b.ContactActive(baseA) })
	cv, ok := b.ContactByPeer(baseA)
	if !ok {
		t.Fatal("no contact on b after approval")
	}
	if cv.MyReserveOfPeer != 400_000_000 || cv.PeerReserveOfMe != 500_000_000 {
		t.Fatalf("reserves after approval = %d/%d, want manual seed 400M / proposer 500M", cv.MyReserveOfPeer, cv.PeerReserveOfMe)
	}
	if len(b.PendingProposals()) != 0 {
		t.Fatal("proposal still pending after approval")
	}
}

func TestManualProposalRefused(t *testing.T) {
	a, b, baseA, baseB := policyPair(t, lpnode.Config{
		ContactPolicy: "manual", ManualSeed: 400_000_000,
	})
	id, err := a.OpenContact(baseB, 500_000_000, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(b.PendingProposals()) == 1 })
	if err := b.RefuseProposal(id, "not our kind of market"); err != nil {
		t.Fatal(err)
	}
	if len(b.PendingProposals()) != 0 {
		t.Fatal("proposal still pending after refusal")
	}
	if _, ok := b.ContactByPeer(baseA); ok {
		t.Fatal("contact exists on b after refusal")
	}
	// The refusal reaches the proposer as a typed error; nothing activates.
	time.Sleep(300 * time.Millisecond)
	if a.ContactActive(baseB) {
		t.Fatal("contact active on proposer after refusal")
	}
	if err := b.RefuseProposal(id, ""); err == nil {
		t.Fatal("second refusal of the same proposal should fail")
	}
}

func TestAutoAcceptCapRefusesOversizeSeed(t *testing.T) {
	a, b, baseA, baseB := policyPair(t, lpnode.Config{
		ContactPolicy: "auto", AutoAcceptSeed: 500_000_000, AutoAcceptMaxSeed: 100_000_000,
	})
	if _, err := a.OpenContact(baseB, 500_000_000, "too big"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, ok := b.ContactByPeer(baseA); ok {
		t.Fatal("oversize proposal was accepted despite the cap")
	}
	if a.ContactActive(baseB) {
		t.Fatal("contact active on proposer despite the cap refusal")
	}
	if len(b.PendingProposals()) != 0 {
		t.Fatal("auto policy must not hold proposals")
	}
}

func TestRefusePolicyOverridesSeed(t *testing.T) {
	a, b, baseA, baseB := policyPair(t, lpnode.Config{
		ContactPolicy: "refuse", AutoAcceptSeed: 500_000_000,
	})
	if _, err := a.OpenContact(baseB, 500_000_000, ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, ok := b.ContactByPeer(baseA); ok {
		t.Fatal("refuse policy accepted a proposal")
	}
	if len(b.PendingProposals()) != 0 {
		t.Fatal("refuse policy held a proposal")
	}
}

func TestManualProposalSurvivesRestore(t *testing.T) {
	baseA, baseB := "https://riverside.example", "https://hilltop.example"
	cfgB := lpnode.Config{
		Base: baseB, Name: "Hilltop", CurrencyName: "Hill", CurrencySymbol: "H",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		ContactPolicy: "manual", ManualSeed: 400_000_000,
		Members: []lpnode.MemberConfig{{Name: "bob", Grant: 100_000_000}},
	}
	st := store.NewFile(filepath.Join(t.TempDir(), "b.json"))
	b, err := lpnode.Restore(cfgB, st)
	if err != nil {
		t.Fatal(err)
	}
	a, err := lpnode.NewNode(lpnode.Config{
		Base: baseA, Name: "Riverside", CurrencyName: "River", CurrencySymbol: "R",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 500_000_000,
		Members:        []lpnode.MemberConfig{{Name: "alice", Grant: 100_000_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	shared := &bus{byBase: map[string]*lpnode.Node{baseA: a, baseB: b}}
	a.SetSender(shared)
	b.SetSender(shared)
	a.Start()
	b.Start()
	id, err := a.OpenContact(baseB, 500_000_000, "durable hold")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(b.PendingProposals()) == 1 })

	// Restart b from its store: the held proposal must still be there.
	b2, err := lpnode.Restore(cfgB, st)
	if err != nil {
		t.Fatal(err)
	}
	shared.byBase[baseB] = b2
	b2.SetSender(shared)
	b2.Start()
	held := b2.PendingProposals()
	if len(held) != 1 || held[0].ID != id || held[0].ProposerSeed != 500_000_000 {
		t.Fatalf("held proposals after restore = %+v", held)
	}
	if err := b2.ApproveProposal(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return a.ContactActive(baseB) && b2.ContactActive(baseA) })
}
