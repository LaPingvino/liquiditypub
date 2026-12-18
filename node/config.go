// Package lpnode is the Profile-A reference node for LiquidityPub v0.2
// (PROTOCOL.md, DESIGN.md). It is a single Go binary that serves the contact
// surface — identity document, signed envelopes, contacts, transfers,
// checkpoints — over HTTP, backed by the append-only ledger in ./ledger. Every
// piece of arithmetic the protocol pins (pool pricing, channel hashes, UD,
// canonical JSON, signatures) is delegated to the conformance package, so this
// node is a thin, auditable shell around the spec's own reference core.
package lpnode

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
)

// MemberConfig seeds a member account at genesis.
type MemberConfig struct {
	// Name is the local part (name@host); matched [a-z0-9_]{1,32} (PROTOCOL §11).
	Name string
	// Grant is an initial balance in micro-units, credited from `issuance` at
	// genesis so the member can transact in a PoC. Real deployments fund members
	// through the UD scheduler; this is a convenience seed.
	Grant int64
	// DisplayName is optional and only revealed if the node policy allows it.
	DisplayName string
}

// Config fully describes a node. Everything here is node-internal policy except
// the fields that surface in the identity document (§3).
type Config struct {
	Base        string // canonical base: https origin, or a directory URL such as https://kafumu.com/lp/g/barreiro (§3)
	Name        string
	Description string

	CurrencyName   string
	CurrencySymbol string

	// Issuance (§3, §10). CPeriodPpm is per-period supply growth in ppm;
	// UDPeriod an ISO-8601 duration string; GenesisUD an initial standard-weight
	// dividend used as a floor while money_supply is small (node policy, §10 —
	// "nodes publish whatever they actually run").
	CPeriodPpm int64
	UDPeriod   string
	GenesisUD  int64

	Transparency string // "public" | "pseudonymous" | "peers"

	// AutoAcceptSeed is the responder seed (our currency) applied when we accept
	// an inbound contact.propose. A PoC convenience: real nodes decide per-peer.
	AutoAcceptSeed int64

	// ContactPolicy decides what an inbound contact.propose gets: "refuse"
	// (always refused), "auto" (accepted at once with AutoAcceptSeed) or
	// "manual" (held as a pending proposal until an operator approves or
	// refuses it — see PendingProposals/ApproveProposal/RefuseProposal).
	// Empty derives the historical behaviour: "auto" when AutoAcceptSeed > 0,
	// else "refuse". Acceptance may be delayed under "manual"; the wire is
	// unchanged — the proposer simply hears nothing until the decision lands
	// (PROTOCOL §6 note).
	ContactPolicy string

	// AutoAcceptMaxSeed caps the proposer's seed under "auto": a proposal
	// offering more than this is refused ("seed-too-large") instead of being
	// matched blindly. Under "manual" the cap does not apply — the operator
	// sees the offered size and decides. Zero means no cap.
	AutoAcceptMaxSeed int64

	// ManualSeed is the responder seed applied when an operator approves a
	// held proposal. Zero falls back to AutoAcceptSeed.
	ManualSeed int64

	// AdjustPolicy decides what an inbound reserve.adjust (§8.4) gets:
	// "auto" (mirrored at once — the historical behaviour) or "manual"
	// (WITHDRAWALS — negative deltas — are held as pending adjusts until an
	// operator approves or refuses them; top-ups still mirror at once).
	// A withdrawal is the one adjust that can hurt: it shrinks the reserve
	// the peer's members price against, so consent for it is an operator
	// decision, not a protocol reflex. Empty derives "auto", so existing
	// deployments are unchanged. Acceptance may be delayed under "manual";
	// the wire is unchanged — the proposer hears nothing until the decision
	// lands (the §6.1 delayed-acceptance note, applied to §8.4). One
	// exception: a full drain that belongs to a closing-with-return the two
	// nodes have both entered (UnlinkWithReturn) is pre-approved — entering
	// the closing WAS the consent. See PendingAdjusts/ApproveAdjust/
	// RefuseAdjust.
	AdjustPolicy string

	// WeakSeedThreshold classifies contacts as WEAK (node policy, like the
	// policies above — invisible on the wire, PROTOCOL §6.2 note): a contact
	// whose seed in our currency is at most this is weak until promoted
	// (see PromoteContact), and weak contacts carry two caps, enforced on
	// this node's side only: a per-payment cap (no single payment may move
	// more than 10% of the reserve it is priced against) and a lifetime
	// net-inflow cap (the value this contact may net us is at most 25% of
	// its seed — the free-loan bound: a link that is paid across and then
	// unlinked can leave us holding at most that much of the peer's value).
	// Zero derives DefaultWeakSeedThreshold (5 K$). A negative value turns
	// weak classification off entirely: no contact is ever weak.
	WeakSeedThreshold int64

	Members []MemberConfig

	// AdminToken gates the out-of-protocol /admin API. When non-empty, mutating
	// admin requests must present it as `Authorization: Bearer <token>`. Empty
	// (the default) leaves the demo API open — acceptable only on a trusted
	// loopback bind.
	AdminToken string

	// BatchUD writes each dividend run as one issuance.ud transaction with an
	// entry per active member, instead of one per member: the log then grows by
	// one record per period whatever the membership (an hourly dividend stays
	// cheap). Node policy; the published amounts are the same.
	BatchUD bool

	// PrivKey is the node signing key. If nil, NewNode generates one.
	PrivKey ed25519.PrivateKey
}

// host extracts the bare host of a base URL. Host is NOT a peer identity:
// two directory-based nodes may share one origin (PROTOCOL §3).
func host(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		// Tolerate bare host:port strings used in tests.
		return strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://")
	}
	return u.Host
}

// normBase canonicalizes a node base for identity comparisons and map
// keying: no trailing slash (PROTOCOL §3).
func normBase(base string) string {
	return strings.TrimRight(base, "/")
}

// peerToken names a peer in filenames and ledger wallet suffixes (§5.1):
// the base's host followed by each path segment, joined with "-". For a
// root-based node the token is exactly the host, so existing wallets and
// outbox files keep their names.
func peerToken(base string) string {
	u, err := url.Parse(normBase(base))
	if err != nil || u.Host == "" {
		return host(base)
	}
	tok := u.Host
	for _, seg := range strings.Split(u.Path, "/") {
		if seg != "" {
			tok += "-" + seg
		}
	}
	return tok
}

// PeerToken returns this node's own §5.1 peer token.
func (n *Node) PeerToken() string { return peerToken(n.cfg.Base) }

// identityPath is the well-known identity document path (§3).
const identityPath = "/.well-known/liquiditypub"

// keyID is the fully-qualified key identifier used in envelope sig.key and
// resolved during verification: <base><identityPath>#<localID> (§4).
func keyID(base, localID string) string {
	return base + identityPath + localID
}

// pubB64 encodes a raw ed25519 public key as base64url without padding (§2).
func pubB64(pub ed25519.PublicKey) string {
	return base64.RawURLEncoding.EncodeToString(pub)
}

// b64 encodes arbitrary bytes as base64url without padding (§2).
func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// IdentityDoc renders the node identity document (§3) as a JSON-ready map.
func (n *Node) IdentityDoc() map[string]any {
	n.mu.Lock()
	defer n.mu.Unlock()
	return map[string]any{
		"lp": "0.2",
		"node": map[string]any{
			"name":        n.cfg.Name,
			"description": n.cfg.Description,
			"base":        n.cfg.Base,
		},
		"currency": map[string]any{
			"name":        n.cfg.CurrencyName,
			"symbol":      n.cfg.CurrencySymbol,
			"micro_units": int64(1_000_000),
		},
		"issuance": map[string]any{
			"type":         "ud",
			"c_period_ppm": n.cfg.CPeriodPpm,
			"ud_period":    n.cfg.UDPeriod,
			"current_ud":   n.currentUD,
		},
		"keys": n.keyDocs(),
		"endpoints": map[string]any{
			"inbox":      "/lp/inbox",
			"outbox":     "/lp/outbox/{peer-token}.json",
			"checkpoint": "/lp/checkpoint.json",
			"log":        "/lp/log/",
		},
		"capabilities": []any{"pull", "push"},
		"transparency": n.cfg.Transparency,
		"peers":        n.peerList(),
		"stats": map[string]any{
			"active_members":  n.activeCountLocked(),
			"ud_weight_total": n.udWeightTotal(),
			"money_supply":    n.led.MoneySupply(),
		},
	}
}

// peerList returns the revealed contact peers (§3), sorted for determinism.
func (n *Node) peerList() []any {
	out := make([]any, 0, len(n.contactByBase))
	for _, c := range n.contactByBase {
		if c.Active && !c.Closed {
			out = append(out, c.PeerBase)
		}
	}
	return out
}

func mustParseKey(pub string) (ed25519.PublicKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(pub)
	if err != nil {
		return nil, fmt.Errorf("decode public key: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public key is %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// SetIdentity renames the node, its currency and its symbol (node policy: a
// community may rename itself; the identity document says so from now on;
// the ledger's amounts are unchanged). Empty arguments keep what's there.
func (n *Node) SetIdentity(name, currency, symbol string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if name != "" {
		n.cfg.Name = name
	}
	if currency != "" {
		n.cfg.CurrencyName = currency
	}
	if symbol != "" {
		n.cfg.CurrencySymbol = symbol
	}
}
