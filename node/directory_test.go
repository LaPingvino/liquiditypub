package lpnode_test

import (
	"encoding/json"
	"testing"
	"time"

	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/store"
)

// Directory-based nodes (PROTOCOL §3, directory amendment): a canonical base
// may carry a path prefix, and peers are identified by the full base — never
// by host. These tests pin the two failure modes the amendment exists to
// prevent: two peers on one origin silently sharing a contact/wallet/outbox,
// and root-based behaviour changing underfoot.

func TestPeerTokenDerivation(t *testing.T) {
	a, _, _, _ := twoNodes(t)
	if got := a.PeerToken(); got != "riverside.example" {
		t.Errorf("root node token = %q, want the bare host (legacy wallet/outbox names)", got)
	}
	d, err := lpnode.NewNode(lpnode.Config{
		Base: "https://kafumu.com/lp/g/barreiro", Name: "Barreiro",
		CurrencyName: "CoffeeBucks", CurrencySymbol: "K$",
		CPeriodPpm: 274, UDPeriod: "PT1H",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.PeerToken(); got != "kafumu.com-lp-g-barreiro" {
		t.Errorf("directory node token = %q, want kafumu.com-lp-g-barreiro", got)
	}
}

func TestDirectoryPeersShareOrigin(t *testing.T) {
	const (
		hubBase = "https://market.example"
		aBase   = "https://hub.example/communities/a"
		bBase   = "https://hub.example/communities/b"
	)
	mk := func(base, name, member string) *lpnode.Node {
		n, err := lpnode.NewNode(lpnode.Config{
			Base: base, Name: name, CurrencyName: name, CurrencySymbol: "X",
			CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
			AutoAcceptSeed: 500_000_000,
			Members:        []lpnode.MemberConfig{{Name: member, Grant: 100_000_000}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	hub := mk(hubBase, "Market", "alice")
	a := mk(aBase, "A", "anna")
	b := mk(bBase, "B", "bert")
	shared := &bus{byBase: map[string]*lpnode.Node{hubBase: hub, aBase: a, bBase: b}}
	for _, n := range []*lpnode.Node{hub, a, b} {
		n.SetSender(shared)
		n.Start()
	}

	if _, err := hub.OpenContact(aBase, 500_000_000, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.OpenContact(bBase, 500_000_000, ""); err != nil {
		t.Fatalf("second directory peer on the same origin refused: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		return hub.ContactActive(aBase) && hub.ContactActive(bBase) &&
			a.ContactActive(hubBase) && b.ContactActive(hubBase)
	})

	// Separate wallets, named by the full-base token.
	if bal := hub.Balance("node:hub.example-communities-a"); bal != 500_000_000 {
		t.Errorf("hub wallet for A = %d, want the 500M seed", bal)
	}
	if bal := hub.Balance("node:hub.example-communities-b"); bal != 500_000_000 {
		t.Errorf("hub wallet for B = %d, want the 500M seed", bal)
	}
	if bal := hub.Balance("node:hub.example"); bal != 0 {
		t.Errorf("hub host wallet = %d, want 0 (host must not be a peer identity)", bal)
	}

	// Separate outboxes.
	if len(hub.OutboxFor("hub.example-communities-a")) == 0 {
		t.Error("hub outbox for A is empty")
	}
	if len(hub.OutboxFor("hub.example-communities-b")) == 0 {
		t.Error("hub outbox for B is empty")
	}

	// A transfer to A settles without touching B's contact.
	tid, err := hub.StartTransfer(aBase, "alice", "anna", 10_000_000, "")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return hub.TransferState(tid) == "SETTLED" })
	if bal := a.Balance("m:anna"); bal != 100_000_000+9_803_921 { // 10M through a balanced 500M/500M pool
		t.Errorf("anna balance = %d, want grant + pooled 9803921", bal)
	}
	if bal := b.Balance("m:bert"); bal != 100_000_000 {
		t.Errorf("bert balance = %d, want untouched grant", bal)
	}
	if view, ok := hub.ContactByPeer(bBase); !ok || view.OpSeq != 0 {
		t.Errorf("B contact after A transfer: ok=%v opSeq=%d, want untouched seed state", ok, view.OpSeq)
	}
}

// TestMigratePeerBaseToDirectory: a peer that changes its canonical base
// (Kafumu groups moving from subdomain identities to directory bases) keeps
// its contact, channel and reserve — under the new token's wallet.
func TestMigratePeerBaseToDirectory(t *testing.T) {
	a, _, baseA, baseB := twoNodes(t)
	if _, err := a.OpenContact(baseB, 500_000_000, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return a.ContactActive(baseB) })

	const newBase = "https://kafumu.com/lp/g/hilltop"
	moved, err := a.MigratePeerBase(baseB, newBase)
	if err != nil || !moved {
		t.Fatalf("migrate: moved=%v err=%v", moved, err)
	}
	if a.ContactActive(baseB) {
		t.Error("old base still resolves after migration")
	}
	if !a.ContactActive(newBase) {
		t.Error("new directory base does not resolve after migration")
	}
	if bal := a.Balance("node:hilltop.example"); bal != 0 {
		t.Errorf("old wallet = %d, want 0 after migration", bal)
	}
	if bal := a.Balance("node:kafumu.com-lp-g-hilltop"); bal != 500_000_000 {
		t.Errorf("new wallet = %d, want the 500M seed", bal)
	}
	if view, ok := a.ContactByPeer(newBase); !ok || view.MyReserveOfPeer != 500_000_000 {
		t.Errorf("migrated contact view: ok=%v reserve=%d", ok, view.MyReserveOfPeer)
	}
	_ = baseA
}

// TestHostEraSnapshotMigration: a persisted contact from the host-keyed era
// (PeerHost set, PeerBase empty; channel state keyed by host) loads as the
// root-based peer https://<host>, with wallets/outboxes unchanged.
func TestHostEraSnapshotMigration(t *testing.T) {
	dir := t.TempDir()
	st := store.NewFile(dir + "/n.json")
	cfgA := lpnode.Config{
		Base: "https://riverside.example", Name: "Riverside", CurrencyName: "River", CurrencySymbol: "R",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000, AutoAcceptSeed: 500_000_000,
		Members: []lpnode.MemberConfig{{Name: "alice", Grant: 100_000_000}},
	}
	a, err := lpnode.Restore(cfgA, st)
	if err != nil {
		t.Fatal(err)
	}
	b, err := lpnode.NewNode(lpnode.Config{
		Base: "https://hilltop.example", Name: "Hilltop", CurrencyName: "Hill", CurrencySymbol: "H",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000, AutoAcceptSeed: 500_000_000,
		Members: []lpnode.MemberConfig{{Name: "bob", Grant: 100_000_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	shared := &bus{byBase: map[string]*lpnode.Node{cfgA.Base: a, "https://hilltop.example": b}}
	a.SetSender(shared)
	b.SetSender(shared)
	a.Start()
	b.Start()
	if _, err := a.OpenContact("https://hilltop.example", 500_000_000, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool { return a.ContactActive("https://hilltop.example") })

	// Rewrite the snapshot into the host-era shape.
	raw, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	var snap map[string]any
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	contacts := snap["contacts"].([]any)
	c0 := contacts[0].(map[string]any)
	c0["PeerBase"] = ""
	if _, ok := snap["out_seq"].(map[string]any)["https://hilltop.example"]; ok {
		os := snap["out_seq"].(map[string]any)
		os["hilltop.example"] = os["https://hilltop.example"]
		delete(os, "https://hilltop.example")
	}
	if in, ok := snap["inbound"].(map[string]any); ok {
		if v, ok2 := in["https://hilltop.example"]; ok2 {
			in["hilltop.example"] = v
			delete(in, "https://hilltop.example")
		}
	}
	out, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(out); err != nil {
		t.Fatal(err)
	}

	a2, err := lpnode.Restore(cfgA, st)
	if err != nil {
		t.Fatal(err)
	}
	if !a2.ContactActive("https://hilltop.example") {
		t.Fatal("migrated contact is not active under its derived base")
	}
	if bal := a2.Balance("node:hilltop.example"); bal != 500_000_000 {
		t.Errorf("migrated wallet = %d, want the 500M seed under the host-named wallet", bal)
	}
}

// The identity document must advertise the §5.1 outbox template with the
// {peer-token} placeholder the spec and pull clients use — a stale
// {peer-host} here sends a directory-based peer to the wrong filename.
func TestIdentityOutboxTemplateUsesPeerToken(t *testing.T) {
	a, _, _, _ := twoNodes(t)
	eps := a.IdentityDoc()["endpoints"].(map[string]any)
	if got := eps["outbox"]; got != "/lp/outbox/{peer-token}.json" {
		t.Errorf("identity outbox template = %q, want /lp/outbox/{peer-token}.json", got)
	}
}
