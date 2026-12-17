// LiquidityPub Pages — live panel + pool simulator.
// Live panel: reads the *public, signed* documents of the running CoffeeBucks
// node on Kafumu (identity + checkpoint). No tracking, no cookies; if the
// fetch fails (e.g. CORS not yet enabled on the lp service) the panel says so
// and the rest of the page stands on its own.
(function () {
  "use strict";
  var BASE = "https://kafumu.com";
  function micro(v) { return (v / 1000000).toLocaleString(undefined, { maximumFractionDigits: 2 }); }
  function set(id, txt) { var e = document.getElementById(id); if (e) e.textContent = txt; }
  function fail(msg) { set("lp-live-status", msg); }

  if (document.getElementById("lp-live")) {
    Promise.all([
      fetch(BASE + "/.well-known/liquiditypub").then(function (r) { if (!r.ok) throw new Error(r.status); return r.json(); }),
      fetch(BASE + "/lp/checkpoint.json").then(function (r) { if (!r.ok) throw new Error(r.status); return r.json(); })
    ]).then(function (docs) {
      var id = docs[0], cp = docs[1];
      set("lp-live-status", "Live from " + BASE + " — signed checkpoint of " + cp.created);
      set("lp-live-currency", id.currency.name + " (" + id.currency.symbol + ")");
      set("lp-live-members", String(id.stats.active_members));
      set("lp-live-supply", micro(id.stats.money_supply) + " " + id.currency.symbol);
      set("lp-live-ud", micro(id.issuance.current_ud) + " " + id.currency.symbol + " per " + id.issuance.ud_period);
      set("lp-live-contacts", String((cp.contacts || []).length));
    }).catch(function () {
      fail("Live data could not be loaded from kafumu.com in this browser (the node is up; its public documents do not yet send CORS headers). You can read them directly: /.well-known/liquiditypub and /lp/checkpoint.json on kafumu.com.");
    });
  }

  // Pool simulator: the exact PROTOCOL §6.2 formula, integer arithmetic via
  // BigInt so the page floors exactly as the conformance vectors do:
  //   dst = floor( R_dst * src / (R_src + src) )
  var form = document.getElementById("lp-pool");
  if (form) {
    var calc = function () {
      var rSrc = BigInt(Math.max(0, parseInt(form.rsrc.value || "0", 10)));
      var rDst = BigInt(Math.max(0, parseInt(form.rdst.value || "0", 10)));
      var src = BigInt(Math.max(0, parseInt(form.src.value || "0", 10)));
      var out = document.getElementById("lp-pool-out");
      if (rSrc + src === 0n || src === 0n) { out.textContent = "Enter an amount to see what arrives."; return; }
      var dst = (rDst * src) / (rSrc + src);
      var spot = rSrc === 0n ? 0 : Number(rDst * 10000n / rSrc) / 10000;
      var got = Number(dst * 10000n / src) / 10000;
      var impact = spot === 0 ? 0 : Math.max(0, (1 - got / spot) * 100);
      out.textContent = "Pays out " + dst.toString() + " units — effective rate " +
        got.toFixed(4) + " vs spot " + spot.toFixed(4) + " (" + impact.toFixed(1) +
        "% price impact). The pool can never run dry; the bigger the payment, the worse its rate.";
    };
    form.addEventListener("input", calc);
    calc();
  }
})();
