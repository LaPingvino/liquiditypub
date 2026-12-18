package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/fed"
	"github.com/LaPingvino/liquiditypub/node/httpapi"
	"github.com/LaPingvino/liquiditypub/node/store"
)

// testRoot is a stand-in root node for the admin API in tests.
func testRoot(t *testing.T, base string) *lpnode.Node {
	t.Helper()
	n, err := lpnode.NewNode(lpnode.Config{Base: base, Name: "Root", CurrencyName: "CoffeeBucks", CurrencySymbol: "K$",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000, Transparency: "pseudonymous"})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

type adminClient struct {
	t    *testing.T
	base string
}

func (c adminClient) call(method, path, body string) (int, []byte) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	var buf strings.Builder
	raw := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for {
		n, err := res.Body.Read(tmp)
		raw = append(raw, tmp[:n]...)
		if err != nil {
			break
		}
	}
	_ = buf
	return res.StatusCode, raw
}

func (c adminClient) ok(method, path, body string) map[string]any {
	c.t.Helper()
	code, raw := c.call(method, path, body)
	if code != 200 {
		c.t.Fatalf("%s %s: %d %s", method, path, code, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		c.t.Fatalf("%s %s: %v (%s)", method, path, err, raw)
	}
	return out
}

func (c adminClient) okList(method, path string) []map[string]any {
	c.t.Helper()
	code, raw := c.call(method, path, "")
	if code != 200 {
		c.t.Fatalf("%s %s: %d %s", method, path, code, raw)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		c.t.Fatalf("%s %s: %v (%s)", method, path, err, raw)
	}
	return out
}

// serveHost starts a host on a real listener (its origin is the server URL,
// so group bases resolve over HTTP exactly as in production).
func serveHost(t *testing.T, cfg func(gid, name string) lpnode.Config) (*Host, adminClient, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://" + l.Addr().String()
	h := NewHost(origin, "g.kafumu.test", func(string) store.Store { return store.Nop{} }, cfg)
	mux := http.NewServeMux()
	mux.Handle("/lp/admin/", adminAPI(h, testRoot(t, origin), nil, "tok"))
	mux.Handle("/lp/g/", groupReads(h))
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return h, adminClient{t, srv.URL}, origin
}

// serveExternal starts a standalone node on its own HTTP surface — the
// "outside world" a Kafumu group federates with.
func serveExternal(t *testing.T, cfg lpnode.Config) (*lpnode.Node, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Base = "http://" + l.Addr().String()
	n, err := lpnode.NewNode(cfg)
	if err != nil {
		t.Fatal(err)
	}
	n.SetSender(fed.New())
	n.Start()
	srv := httptest.NewUnstartedServer(httpapi.Handler(n))
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return n, cfg.Base
}

func manualGroupCfg(gid, name string) lpnode.Config {
	c := groupCfg(gid, name)
	c.ContactPolicy = "manual"
	c.ManualSeed = 100_000_000
	c.AdjustPolicy = "manual"
	return c
}

// Round 2: link → pay → unlink through the admin API. Closing settles
// nothing: the reserves stay exactly where they were, on both sides; new
// transfers are refused; a second unlink is an error, not a no-op.
func TestAdminUnlink(t *testing.T) {
	h, adm, _ := serveHost(t, groupCfg)
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	adm.ok("POST", "/lp/admin/group", `{"gid":"arnhem","name":"Arnhem"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"barreiro","member":"u0a1b2c3d4e5f6071"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"arnhem","member":"u2222222222222222"}`)
	if _, err := h.RunUD(); err != nil {
		t.Fatal(err)
	}
	adm.ok("POST", "/lp/admin/link", `{"a":"barreiro","b":"arnhem"}`)
	waitFor(t, "the link", func() bool {
		return h.Group("barreiro").ContactActive(h.Base("arnhem")) && h.Group("arnhem").ContactActive(h.Base("barreiro"))
	})
	tr := adm.ok("POST", "/lp/admin/transfer", `{"from_gid":"barreiro","from":"u0a1b2c3d4e5f6071","to_gid":"arnhem","to":"u2222222222222222","amount":100000}`)
	waitFor(t, "settled", func() bool {
		return adm.ok("GET", "/lp/admin/transfer?gid=barreiro&id="+tr["id"].(string), "")["state"] == "SETTLED"
	})
	before, ok := h.Group("barreiro").ContactByPeer(h.Base("arnhem"))
	if !ok {
		t.Fatal("no contact before unlink")
	}
	// The operator's contact list shows the pool, marked internal.
	contacts := adm.okList("GET", "/lp/admin/contacts?gid=barreiro")
	if len(contacts) != 1 || contacts[0]["peer_base"] != h.Base("arnhem") || contacts[0]["internal"] != true || contacts[0]["active"] != true {
		t.Fatalf("contacts: %v", contacts)
	}
	adm.ok("POST", "/lp/admin/unlink", `{"gid":"barreiro","peer_base":"`+h.Base("arnhem")+`"}`)
	waitFor(t, "both sides closed", func() bool {
		a, _ := h.Group("barreiro").ContactByPeer(h.Base("arnhem"))
		b, _ := h.Group("arnhem").ContactByPeer(h.Base("barreiro"))
		return a.Closed && b.Closed
	})
	after, _ := h.Group("barreiro").ContactByPeer(h.Base("arnhem"))
	if after.MyReserveOfPeer != before.MyReserveOfPeer || after.PeerReserveOfMe != before.PeerReserveOfMe {
		t.Fatalf("unlink moved the reserves: %d/%d -> %d/%d", before.MyReserveOfPeer, before.PeerReserveOfMe, after.MyReserveOfPeer, after.PeerReserveOfMe)
	}
	if code, raw := adm.call("POST", "/lp/admin/transfer", `{"from_gid":"barreiro","from":"u0a1b2c3d4e5f6071","to_gid":"arnhem","to":"u2222222222222222","amount":1000}`); code != 400 {
		t.Fatalf("a transfer crossed an unlinked contact: %d %s", code, raw)
	}
	if code, raw := adm.call("POST", "/lp/admin/unlink", `{"gid":"barreiro","peer_base":"`+h.Base("arnhem")+`"}`); code != 400 {
		t.Fatalf("a second unlink went through: %d %s", code, raw)
	}
}

// Round 3 regression guard: groups run a manual policy for the outside
// world, but a Kafumu link between two groups must behave exactly as it
// did under auto-accept — the members' ask is the approval (Host.Link).
func TestAdminLinkUnderManualPolicy(t *testing.T) {
	h, adm, _ := serveHost(t, manualGroupCfg)
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	adm.ok("POST", "/lp/admin/group", `{"gid":"arnhem","name":"Arnhem"}`)
	adm.ok("POST", "/lp/admin/link", `{"a":"barreiro","b":"arnhem"}`)
	waitFor(t, "the link under manual policy", func() bool {
		return h.Group("barreiro").ContactActive(h.Base("arnhem")) && h.Group("arnhem").ContactActive(h.Base("barreiro"))
	})
	if props := adm.okList("GET", "/lp/admin/proposals?gid=arnhem"); len(props) != 0 {
		t.Fatalf("an internal link left a held proposal behind: %v", props)
	}
}

// Round 3: a group opens a contact to a node that lives somewhere else
// entirely — real HTTP both ways, the group's public inbox included.
func TestGroupOpensExternalContact(t *testing.T) {
	h, adm, _ := serveHost(t, groupCfg)
	ext, extBase := serveExternal(t, lpnode.Config{
		Name: "Elsewhere", CurrencyName: "Far", CurrencySymbol: "F",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 500_000_000,
	})
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	out := adm.ok("POST", "/lp/admin/contact/open", `{"gid":"barreiro","peer_base":"`+extBase+`","seed":100000000}`)
	if out["contact_id"] == "" {
		t.Fatalf("open: %v", out)
	}
	gbase := h.Base("barreiro")
	waitFor(t, "external contact active on both sides", func() bool {
		return h.Group("barreiro").ContactActive(extBase) && ext.ContactActive(gbase)
	})
	cv, _ := ext.ContactByPeer(gbase)
	if cv.MyReserveOfPeer != 500_000_000 || cv.PeerReserveOfMe != 100_000_000 {
		t.Fatalf("external reserves = %d/%d", cv.MyReserveOfPeer, cv.PeerReserveOfMe)
	}
	// The group's contacts list names the peer as external (no gid).
	contacts := adm.okList("GET", "/lp/admin/contacts?gid=barreiro")
	if len(contacts) != 1 || contacts[0]["peer_base"] != extBase || contacts[0]["internal"] != nil {
		t.Fatalf("contacts: %v", contacts)
	}
}

// Round 3: an outside node's proposal to a manual-policy group is held —
// nothing booked — until the operator approves it through the admin API;
// a second proposal can be refused the same way.
func TestExternalProposalHeldAndDecided(t *testing.T) {
	h, adm, _ := serveHost(t, manualGroupCfg)
	ext, extBase := serveExternal(t, lpnode.Config{
		Name: "Elsewhere", CurrencyName: "Far", CurrencySymbol: "F",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 500_000_000,
	})
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	gbase := h.Base("barreiro")
	cid, err := ext.OpenContact(gbase, 300_000_000, "may we?")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the proposal held", func() bool {
		props := adm.okList("GET", "/lp/admin/proposals?gid=barreiro")
		return len(props) == 1 && props[0]["contact_id"] == cid && props[0]["from_base"] == extBase
	})
	if h.Group("barreiro").ContactActive(extBase) {
		t.Fatal("a held proposal activated the contact")
	}
	adm.ok("POST", "/lp/admin/proposals/approve", `{"gid":"barreiro","contact_id":"`+cid+`"}`)
	waitFor(t, "approved contact active on both sides", func() bool {
		return h.Group("barreiro").ContactActive(extBase) && ext.ContactActive(gbase)
	})
	cv, _ := h.Group("barreiro").ContactByPeer(extBase)
	if cv.MyReserveOfPeer != 100_000_000 || cv.PeerReserveOfMe != 300_000_000 {
		t.Fatalf("reserves after approval = %d/%d, want manual seed 100M / offered 300M", cv.MyReserveOfPeer, cv.PeerReserveOfMe)
	}

	// Refusal: a second outsider proposes; the operator says no.
	ext2, ext2Base := serveExternal(t, lpnode.Config{
		Name: "Other", CurrencyName: "Off", CurrencySymbol: "O",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 500_000_000,
	})
	cid2, err := ext2.OpenContact(gbase, 300_000_000, "us too")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second proposal held", func() bool {
		return len(adm.okList("GET", "/lp/admin/proposals?gid=barreiro")) == 1
	})
	adm.ok("POST", "/lp/admin/proposals/refuse", `{"gid":"barreiro","contact_id":"`+cid2+`","note":"not now"}`)
	if props := adm.okList("GET", "/lp/admin/proposals?gid=barreiro"); len(props) != 0 {
		t.Fatalf("proposals after refusal: %v", props)
	}
	if _, ok := h.Group("barreiro").ContactByPeer(ext2Base); ok {
		t.Fatal("a refused proposal left a contact behind")
	}
}

// Consent unlink, internal: link → pay → unlink-return between two
// groups (both running the production manual policies). Both reserves
// come back to their treasuries in full — the amounts each side held
// after the payment, not the original seeds — and both contacts close.
func TestUnlinkWithReturnInternal(t *testing.T) {
	h, adm, _ := serveHost(t, manualGroupCfg)
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	adm.ok("POST", "/lp/admin/group", `{"gid":"arnhem","name":"Arnhem"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"barreiro","member":"u0a1b2c3d4e5f6071"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"arnhem","member":"u2222222222222222"}`)
	if _, err := h.RunUD(); err != nil {
		t.Fatal(err)
	}
	adm.ok("POST", "/lp/admin/link", `{"a":"barreiro","b":"arnhem"}`)
	waitFor(t, "the link", func() bool {
		return h.Group("barreiro").ContactActive(h.Base("arnhem")) && h.Group("arnhem").ContactActive(h.Base("barreiro"))
	})
	tr := adm.ok("POST", "/lp/admin/transfer", `{"from_gid":"barreiro","from":"u0a1b2c3d4e5f6071","to_gid":"arnhem","to":"u2222222222222222","amount":100000}`)
	waitFor(t, "settled", func() bool {
		return adm.ok("GET", "/lp/admin/transfer?gid=barreiro&id="+tr["id"].(string), "")["state"] == "SETTLED"
	})
	aBefore, _ := h.Group("barreiro").ContactByPeer(h.Base("arnhem"))
	bBefore, _ := h.Group("arnhem").ContactByPeer(h.Base("barreiro"))
	aMember := h.Group("barreiro").Balance("m:u0a1b2c3d4e5f6071")
	bMember := h.Group("arnhem").Balance("m:u2222222222222222")

	adm.ok("POST", "/lp/admin/unlink-return", `{"gid":"barreiro","peer_base":"`+h.Base("arnhem")+`"}`)

	aAfter, _ := h.Group("barreiro").ContactByPeer(h.Base("arnhem"))
	bAfter, _ := h.Group("arnhem").ContactByPeer(h.Base("barreiro"))
	if !aAfter.Closed || !bAfter.Closed {
		t.Fatalf("contacts after unlink-return: closed %v/%v", aAfter.Closed, bAfter.Closed)
	}
	if aAfter.MyReserveOfPeer != 0 || aAfter.PeerReserveOfMe != 0 || bAfter.MyReserveOfPeer != 0 || bAfter.PeerReserveOfMe != 0 {
		t.Fatalf("reserves not returned: A %d/%d B %d/%d", aAfter.MyReserveOfPeer, aAfter.PeerReserveOfMe, bAfter.MyReserveOfPeer, bAfter.PeerReserveOfMe)
	}
	// Each treasury recovered exactly the reserve its side held after the
	// payment (the seeds were booked from issuance, so treasuries were 0).
	if got := h.Group("barreiro").Balance("treasury"); got != aBefore.MyReserveOfPeer {
		t.Fatalf("barreiro treasury = %d, want its reserve back (%d)", got, aBefore.MyReserveOfPeer)
	}
	if got := h.Group("arnhem").Balance("treasury"); got != bBefore.MyReserveOfPeer {
		t.Fatalf("arnhem treasury = %d, want its reserve back (%d)", got, bBefore.MyReserveOfPeer)
	}
	// The payment itself is untouched.
	if got := h.Group("barreiro").Balance("m:u0a1b2c3d4e5f6071"); got != aMember {
		t.Fatalf("payer balance moved: %d -> %d", aMember, got)
	}
	if got := h.Group("arnhem").Balance("m:u2222222222222222"); got != bMember {
		t.Fatalf("payee balance moved: %d -> %d", bMember, got)
	}
	// The admin contacts list shows the finished state.
	contacts := adm.okList("GET", "/lp/admin/contacts?gid=barreiro")
	if len(contacts) != 1 || contacts[0]["closed"] != true {
		t.Fatalf("contacts after unlink-return: %v", contacts)
	}
}

// Consent at the border: an external node's withdrawal against a group
// (manual adjust policy) is HELD — the group's mirror does not move —
// until the operator decides through the same proposals surface that
// holds contact proposals. Refusal first (nothing moves, the peer's
// pending op is released), then a fresh drain, approved.
func TestExternalDrainHeld(t *testing.T) {
	h, adm, _ := serveHost(t, manualGroupCfg)
	ext, extBase := serveExternal(t, lpnode.Config{
		Name: "Elsewhere", CurrencyName: "Far", CurrencySymbol: "F",
		CPeriodPpm: 274, UDPeriod: "P1D", GenesisUD: 1_000_000,
		AutoAcceptSeed: 500_000_000,
	})
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	adm.ok("POST", "/lp/admin/contact/open", `{"gid":"barreiro","peer_base":"`+extBase+`","seed":100000000}`)
	gbase := h.Base("barreiro")
	waitFor(t, "external contact active", func() bool {
		return h.Group("barreiro").ContactActive(extBase) && ext.ContactActive(gbase)
	})

	adjusts := func() []map[string]any {
		var out []map[string]any
		for _, p := range adm.okList("GET", "/lp/admin/proposals?gid=barreiro") {
			if p["kind"] == "adjust" {
				out = append(out, p)
			}
		}
		return out
	}
	if _, err := ext.AdjustReserve(gbase, -200_000_000, "taking some back"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the withdrawal held", func() bool { return len(adjusts()) == 1 })
	held := adjusts()[0]
	if held["from_base"] != extBase || held["delta"].(float64) != -200_000_000 {
		t.Fatalf("held adjust: %v", held)
	}
	if cv, _ := h.Group("barreiro").ContactByPeer(extBase); cv.PeerReserveOfMe != 500_000_000 {
		t.Fatalf("the group's mirror moved while held: %d", cv.PeerReserveOfMe)
	}
	adm.ok("POST", "/lp/admin/proposals/refuse", `{"gid":"barreiro","adjust_id":"`+held["adjust_id"].(string)+`","note":"not today"}`)
	waitFor(t, "the refusal released the peer", func() bool {
		cv, _ := ext.ContactByPeer(gbase)
		return !cv.Busy
	})
	if cv, _ := ext.ContactByPeer(gbase); cv.MyReserveOfPeer != 500_000_000 {
		t.Fatalf("the peer's reserve moved after refusal: %d", cv.MyReserveOfPeer)
	}
	if n := len(adjusts()); n != 0 {
		t.Fatalf("%d adjusts still held after refusal", n)
	}

	// A fresh drain, approved this time: both sides' books follow.
	if _, err := ext.AdjustReserve(gbase, -500_000_000, "all of it"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the drain held", func() bool { return len(adjusts()) == 1 })
	adm.ok("POST", "/lp/admin/proposals/approve", `{"gid":"barreiro","adjust_id":"`+adjusts()[0]["adjust_id"].(string)+`"}`)
	waitFor(t, "the approved drain mirrored", func() bool {
		cv, _ := h.Group("barreiro").ContactByPeer(extBase)
		return cv.PeerReserveOfMe == 0
	})
	waitFor(t, "the peer's own drain landed", func() bool {
		cv, _ := ext.ContactByPeer(gbase)
		return cv.MyReserveOfPeer == 0 && !cv.Busy
	})
	// The group's own reserve is untouched, and the contact stays open:
	// approval made the withdrawal mutual, it did not unlink anything.
	if cv, _ := h.Group("barreiro").ContactByPeer(extBase); cv.MyReserveOfPeer != 100_000_000 || !cv.Active || cv.Closed {
		t.Fatalf("group contact after approved drain: %+v", cv)
	}
}

// Round 3 surface check: the group inbox route exists for POST (a malformed
// envelope gets the protocol's verdict, not a 404), while other POSTs to a
// group's surface stay refused.
func TestGroupInboxRoute(t *testing.T) {
	_, adm, origin := serveHost(t, groupCfg)
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	res, err := http.Post(origin+"/lp/g/barreiro/lp/inbox", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode == 404 || res.StatusCode == 405 {
		t.Fatalf("group inbox POST: %d (route missing)", res.StatusCode)
	}
	res, err = http.Post(origin+"/lp/g/barreiro/lp/checkpoint.json", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatalf("POST to a group document: %d, want 404", res.StatusCode)
	}
	res, err = http.Get(origin + "/lp/g/barreiro/lp/checkpoint.json")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("group checkpoint GET: %d", res.StatusCode)
	}
}

// Round 4: an exported snapshot restores into the same node — identity,
// checkpoint and pool state all equal.
func TestExportRestoresEquivalentNode(t *testing.T) {
	h, adm, _ := serveHost(t, groupCfg)
	adm.ok("POST", "/lp/admin/group", `{"gid":"barreiro","name":"Barreiro"}`)
	adm.ok("POST", "/lp/admin/group", `{"gid":"arnhem","name":"Arnhem"}`)
	adm.ok("POST", "/lp/admin/member", `{"gid":"barreiro","member":"u0a1b2c3d4e5f6071"}`)
	if _, err := h.RunUD(); err != nil {
		t.Fatal(err)
	}
	adm.ok("POST", "/lp/admin/link", `{"a":"barreiro","b":"arnhem"}`)
	waitFor(t, "the link", func() bool { return h.Group("barreiro").ContactActive(h.Base("arnhem")) })

	code, data := adm.call("GET", "/lp/admin/export?gid=barreiro", "")
	if code != 200 {
		t.Fatalf("export: %d %s", code, data)
	}
	f := store.NewFile(filepath.Join(t.TempDir(), "snap.json"))
	if err := f.Save(data); err != nil {
		t.Fatal(err)
	}
	orig := h.Group("barreiro")
	cfg := groupCfg("barreiro", "Barreiro")
	cfg.Base = h.Base("barreiro")
	restored, err := lpnode.Restore(cfg, f)
	if err != nil {
		t.Fatal(err)
	}
	oid, rid := orig.IdentityDoc(), restored.IdentityDoc()
	if oid["node"] != nil && rid["node"].(map[string]any)["base"] != oid["node"].(map[string]any)["base"] {
		t.Fatalf("identity base differs: %v vs %v", rid["node"], oid["node"])
	}
	ocp, rcp := orig.Checkpoint(), restored.Checkpoint()
	for _, k := range []string{"log_hash", "money_supply", "member_count", "current_ud"} {
		if ocp[k] != rcp[k] {
			t.Fatalf("checkpoint %s differs: %v vs %v", k, rcp[k], ocp[k])
		}
	}
	ocv, _ := orig.ContactByPeer(h.Base("arnhem"))
	rcv, ok := restored.ContactByPeer(h.Base("arnhem"))
	if !ok || ocv != rcv {
		t.Fatalf("contact differs after restore: %+v vs %+v", rcv, ocv)
	}
	// The root exports too (no gid).
	if code, _ := adm.call("GET", "/lp/admin/export", ""); code != 200 {
		t.Fatalf("root export: %d", code)
	}
}
