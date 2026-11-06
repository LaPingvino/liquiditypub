package lpnode

import (
	"testing"
	"time"
)

// RunUDDue: the first run starts the clock; a run after three missed hourly
// periods issues all three, stamped 11:00, 12:00, 13:00 — the same balances
// as a scheduler that ran on time; a second run in the same period issues
// nothing.
func TestRunUDDueCatchesUp(t *testing.T) {
	late, onTime := leaveNode(t), leaveNode(t)
	for _, n := range []*Node{late, onTime} {
		n.cfg.UDPeriod, n.cfg.BatchUD = "PT1H", true
	}
	at := func(n *Node, s string) {
		tm, _ := time.Parse(time.RFC3339, s)
		n.SetClock(func() time.Time { return tm })
	}
	run := func(n *Node, when string, want int) {
		t.Helper()
		at(n, when)
		got, err := n.RunUDDue()
		if err != nil || got != want {
			t.Fatalf("at %s: %d periods (%v), want %d", when, got, err, want)
		}
	}
	run(late, "2026-11-06T10:20:00Z", 0) // starts the clock
	run(onTime, "2026-11-06T10:20:00Z", 0)
	before := late.Ledger().Len()
	run(onTime, "2026-11-06T11:00:30Z", 1)
	run(onTime, "2026-11-06T12:01:00Z", 1)
	run(onTime, "2026-11-06T13:02:00Z", 1)
	run(late, "2026-11-06T13:05:00Z", 3)
	run(late, "2026-11-06T13:59:59Z", 0)
	recs := late.Ledger().Records()[before:]
	if len(recs) != 3 {
		t.Fatalf("%d records, want 3", len(recs))
	}
	for i, want := range []string{"2026-11-06T11:00:00Z", "2026-11-06T12:00:00Z", "2026-11-06T13:00:00Z"} {
		if recs[i].Tx.Created != want {
			t.Errorf("period %d stamped %s, want %s", i, recs[i].Tx.Created, want)
		}
	}
	for _, m := range []string{"ana", "bea", "cai", "dan"} {
		if bal(late, m) != bal(onTime, m) {
			t.Errorf("%s: %d caught up, %d on time", m, bal(late, m), bal(onTime, m))
		}
	}
	if err := late.Ledger().VerifyChain(); err != nil {
		t.Fatal(err)
	}
}

func TestParsePeriod(t *testing.T) {
	for s, want := range map[string]time.Duration{"P1D": 24 * time.Hour, "PT1H": time.Hour, "P1DT12H": 36 * time.Hour, "PT30M": 30 * time.Minute, "P1W": 7 * 24 * time.Hour} {
		if got, err := ParsePeriod(s); err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", s, got, err, want)
		}
	}
	for _, s := range []string{"", "P", "1D", "PT", "P1M", "PT1D", "P1H"} {
		if _, err := ParsePeriod(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}
