// Command gae serves a LiquidityPub node on Google App Engine (Profile B,
// PROTOCOL §12; beads joop-3mu). First user: Kafumu's CoffeeBucks (K$),
// deployed as the service "lp" behind kafumu.com.
//
// Configuration comes from the environment (app.yaml), never secrets; the
// node's state, key and admin token live in Datastore (dsstore.go):
//
//	LP_BASE      public origin, e.g. https://kafumu.com
//	LP_NAME      node name
//	LP_DESC      one-line description
//	LP_CURRENCY  currency name (CoffeeBucks)
//	LP_SYMBOL    currency symbol (K$)
//	LP_NODE_ID   the node's id in Datastore (coffeebucks)
//	LP_CONTACT_POLICY      root contact policy: refuse | auto | manual
//	LP_AUTO_ACCEPT_SEED    root responder seed under "auto" (micro-units)
//	LP_AUTO_ACCEPT_MAX_SEED  cap on a proposer's seed under "auto"
//	LP_MANUAL_SEED         root responder seed when approving by hand
//	LP_ADJUST_POLICY       root adjust policy: auto | manual (manual holds
//	                       inbound reserve withdrawals for the operator)
//	LP_WEAK_SEED           weak-seed threshold in micro-units (root and
//	                       groups): contacts seeded at or below it are
//	                       weak until promoted; unset = the node's 5 K$
//	PORT         set by App Engine
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"cloud.google.com/go/datastore"
	lpnode "github.com/LaPingvino/liquiditypub/node"
	"github.com/LaPingvino/liquiditypub/node/fed"
	"github.com/LaPingvino/liquiditypub/node/httpapi"
	"github.com/LaPingvino/liquiditypub/node/store"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// envInt reads an integer (micro-unit amounts, policy knobs) from the
// environment; a malformed value is a startup error, never a silent zero.
func envInt(k string, def int64) int64 {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		log.Fatalf("%s=%q: %v", k, v, err)
	}
	return n
}

func main() {
	base := env("LP_BASE", "http://localhost:"+env("PORT", "8080"))
	nodeID := env("LP_NODE_ID", "coffeebucks")
	cfg := lpnode.Config{
		Base:           base,
		Name:           env("LP_NAME", "CoffeeBucks"),
		Description:    env("LP_DESC", "CoffeeBucks (K$): Kafumu's local currency, a Universal Dividend for every member"),
		CurrencyName:   env("LP_CURRENCY", "CoffeeBucks"),
		CurrencySymbol: env("LP_SYMBOL", "K$"),
		// Hourly, so a new member has something within the hour (Joop); one
		// batched record per run keeps the log small. 11 ppm/hour ≈ 10.1 %/year
		// (integer ppm can't do 274/24 exactly); the floor is a day's 1 K$ / 24.
		CPeriodPpm:   11,
		UDPeriod:     "PT1H",
		GenesisUD:    1_000_000 / 24,
		BatchUD:      true,
		Transparency: "pseudonymous",
		// The root node's contact policy is the operator's, from the
		// environment; unset, it refuses proposals, as it always has.
		ContactPolicy:     env("LP_CONTACT_POLICY", ""),
		AutoAcceptSeed:    envInt("LP_AUTO_ACCEPT_SEED", 0),
		AutoAcceptMaxSeed: envInt("LP_AUTO_ACCEPT_MAX_SEED", 0),
		ManualSeed:        envInt("LP_MANUAL_SEED", 0),
		AdjustPolicy:      env("LP_ADJUST_POLICY", ""),
		WeakSeedThreshold: envInt("LP_WEAK_SEED", 0),
	}
	// Kafumu's groups (VISION §4): each its own K$ node on this host.
	groupCfg := func(gid, name string) lpnode.Config {
		c := cfg
		c.Name, c.Description = name, name+": a CoffeeBucks group on Kafumu"
		c.CurrencyName = "CoffeeBucks " + name
		c.AutoAcceptSeed = 100 * 1_000_000 // a link is seeded with a hundred days of dividend a side (100 K$): UD parity
		// A group's outside proposals wait for a human (the group's own
		// people, in the Kafumu UI); Kafumu's internal links are approved
		// by the ask itself — see Host.Link.
		c.ContactPolicy = "manual"
		c.ManualSeed = 100 * 1_000_000
		// Same for reserve withdrawals from outside: held for a human.
		// Internal adjusts are another group's business on this same
		// host, and the flows that produce them (Host.Link, the combined
		// unlink-with-return) carry the members' consent with them — a
		// closing's own drains are pre-approved by the node itself.
		c.AdjustPolicy = "manual"
		// Weak links: the same threshold as the root (LP_WEAK_SEED,
		// defaulting to the node's 5 K$ in Config).
		c.WeakSeedThreshold = envInt("LP_WEAK_SEED", 0)
		return c
	}
	ctx := context.Background()
	var db *datastore.Client
	var n *lpnode.Node
	var h *Host
	var err error
	if project := env("GOOGLE_CLOUD_PROJECT", env("DATASTORE_PROJECT_ID", "")); project != "" {
		// On App Engine (or against the emulator): every node lives in
		// Datastore, the admin token too; a second writer makes this process
		// exit and restart from what's stored rather than fork a ledger.
		if db, err = datastore.NewClient(ctx, project); err != nil {
			log.Fatal(err)
		}
		if cfg.AdminToken, err = adminToken(ctx, db, nodeID); err != nil {
			log.Fatal(err)
		}
		n, err = lpnode.Restore(cfg, exitOnConflict{NewDSStore(db, nodeID)})
		h = NewHost(base, env("LP_GROUP_DOMAIN", "g.kafumu.com"), func(id string) store.Store { return exitOnConflict{NewDSStore(db, id)} }, groupCfg)
	} else {
		// Local, no Datastore: in memory, and the admin API closed (a random
		// token nobody knows).
		tok := make([]byte, 32)
		rand.Read(tok)
		cfg.AdminToken = hex.EncodeToString(tok)
		n, err = lpnode.NewNode(cfg)
		h = NewHost(base, env("LP_GROUP_DOMAIN", "g.kafumu.com"), func(string) store.Store { return store.Nop{} }, groupCfg)
	}
	if err != nil {
		log.Fatal(err)
	}
	n.SetSender(fed.New())
	n.Start()
	n.StartExpirySweeper(30*time.Second, make(chan struct{}))
	n.StartKeyRefresher(5*time.Minute, make(chan struct{}))
	// The root pulls too (§5.1): push alone would leave a contact whose
	// peer only publishes an outbox permanently unreconciled.
	n.StartPulling(5*time.Minute, make(chan struct{}))
	if db != nil {
		if err := openGroups(ctx, db, h); err != nil {
			log.Fatal(err)
		}
	}

	addr := ":" + env("PORT", "8080")
	log.Printf("%s (%s) serving at %s, base %s", cfg.Name, cfg.CurrencySymbol, addr, base)
	mux := http.NewServeMux()
	// The hourly dividend (PROTOCOL §10: issuance is driven by a scheduler,
	// never by request handling), for the node and every group: App Engine
	// cron calls this; the header is set only by cron (App Engine strips it
	// from outside requests).
	mux.HandleFunc("/cron/ud", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Appengine-Cron") != "true" {
			http.NotFound(w, r)
			return
		}
		issued, err := n.RunUDDue()
		if err != nil {
			log.Printf("ud: %v", err)
			http.Error(w, "ud failed", http.StatusInternalServerError)
			return
		}
		groups, err := h.RunUDDue()
		if err != nil {
			log.Printf("ud: groups: %v", err)
			http.Error(w, "ud failed", http.StatusInternalServerError)
			return
		}
		if db != nil {
			if gone, err := sweepGroups(r.Context(), db, h, time.Now()); err != nil {
				log.Printf("sweep groups: %v", err)
			} else if gone > 0 {
				log.Printf("sweep groups: %d deleted", gone)
			}
		}
		log.Printf("ud: %d periods caught up; %d groups", issued, groups)
		w.Write([]byte("ok\n"))
	})
	mux.Handle("/lp/admin/", adminAPI(h, n, db, cfg.AdminToken))
	mux.Handle("/lp/g/", corsPublic(groupReads(h)))
	mux.Handle("/", corsPublic(httpapi.Handler(n)))
	log.Fatal(http.ListenAndServe(addr, settleFirst(n, h, mux)))
}

// exitOnConflict: when another writer saved first, this process's state is
// stale; exiting lets App Engine start a fresh instance that loads the truth.
type exitOnConflict struct{ *DSStore }

func (e exitOnConflict) Save(data []byte) error {
	err := e.DSStore.Save(data)
	if err == ErrConflict {
		log.Fatalf("%v: exiting to reload", err)
	}
	return err
}

// corsPublic lets any web page read the node's public, signed documents
// (identity, checkpoint, log, outboxes) — they are public in every
// transparency mode (PROTOCOL §9.3), and the GitHub Pages site's live panel
// reads them from lapingvino.github.io. GET only; writes still go through
// the signed-envelope inbox, never CORS. The admin API is never wrapped.
func corsPublic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		next.ServeHTTP(w, r)
	})
}

// settleFirst issues the dividend periods that have come due — for the node
// and every group — before any request is handled, so balances are current
// whenever someone looks and every change (a payment, a member joining or
// leaving) lands after the periods before it, exactly as an on-time
// scheduler would have ordered them (PROTOCOL §10, settled on request). The
// hourly cron is gone; a daily one stays as a backstop for quiet days.
func settleFirst(n *lpnode.Node, h *Host, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := n.RunUDDue(); err != nil {
			log.Printf("ud: %v", err)
		}
		if _, err := h.RunUDDue(); err != nil {
			log.Printf("ud: groups: %v", err)
		}
		next.ServeHTTP(w, r)
	})
}
