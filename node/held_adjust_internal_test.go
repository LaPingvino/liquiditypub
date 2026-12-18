package lpnode

import (
	"testing"
)

// A held adjust is keyed by adjust_id, not envelope id: a re-delivery of
// the same withdrawal under a FRESH envelope (the proposer's retry after
// a restart, say) must not book a second hold — and the eventual approval
// must mirror it exactly once. route() is called directly here (it does
// no signature work; ProcessInbound did that before routing).
func TestHeldAdjustDedupByAdjustID(t *testing.T) {
	b, err := NewNode(Config{
		Base: "https://hilltop.example", Name: "Hilltop", CurrencyName: "Hill", CurrencySymbol: "H",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AdjustPolicy: "manual",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &Contact{
		ID: "urn:uuid:contact", PeerBase: "https://riverside.example", PeerHost: "riverside.example",
		Active: true, MyReserveOfPeer: 500_000_000, PeerReserveOfMe: 500_000_000,
	}
	if err := c.applySeed(); err != nil {
		t.Fatal(err)
	}
	b.contacts[c.ID] = c
	b.contactByBase[c.PeerBase] = c

	adjust := func(envID string) map[string]any {
		return map[string]any{
			"id": envID, "type": "reserve.adjust", "from": c.PeerBase, "to": b.cfg.Base,
			"payload": map[string]any{
				"contact_id": c.ID, "op_seq": int64(0), "adjust_id": "adj-1",
				"my_delta": int64(-200_000_000), "memo": "taking some back",
			},
		}
	}
	b.mu.Lock()
	if reply := b.route(adjust("env-1")); reply != nil {
		t.Fatalf("a held adjust answered: %v", reply["type"])
	}
	if reply := b.route(adjust("env-2")); reply != nil {
		t.Fatalf("a re-delivered held adjust answered: %v", reply["type"])
	}
	b.mu.Unlock()
	if got := len(b.PendingAdjusts()); got != 1 {
		t.Fatalf("held adjusts = %d, want exactly 1 (dedup by adjust_id)", got)
	}
	if err := b.ApproveAdjust("adj-1"); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	got := c.PeerReserveOfMe
	b.mu.Unlock()
	if got != 300_000_000 {
		t.Fatalf("mirror after one approval = %d, want 300M (applied exactly once)", got)
	}
}
