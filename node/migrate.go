package lpnode

import (
	"fmt"
	"strings"
	"time"

	"github.com/LaPingvino/liquiditypub/node/ledger"
)

// MigratePeerBase renames a contact peer's canonical base (e.g. a hosted
// group moving from a subdomain identity to its directory base, §3) without
// changing the contact's identity, history or reserves: the contact keeps its
// id, channel roots and mirrored reserves; the ledger balance moves from the
// old §5.1 token's wallet to the new one's in a single balanced transaction
// (the append-only history is never rewritten); channel bookkeeping and
// outboxes are re-keyed; the peer's keys are re-registered under key ids
// built from the new base (the key material is unchanged). Returns false
// when there is no contact under oldBase.
func (n *Node) MigratePeerBase(oldBase, newBase string) (bool, error) {
	oldBase, newBase = normBase(oldBase), normBase(newBase)
	if oldBase == newBase {
		return false, nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.contactByBase[oldBase]
	if c == nil {
		return false, nil
	}
	if _, exists := n.contactByBase[newBase]; exists {
		return false, fmt.Errorf("a contact with %s already exists", newBase)
	}
	oldTok, newTok := peerToken(oldBase), peerToken(newBase)
	if bal := n.led.Balance(ledger.NodeWalletPrefix + oldTok); bal != 0 {
		if _, err := n.led.Append(ledger.Tx{
			ID:      newID(),
			Type:    ledger.TxReserveAdjust,
			Ref:     "base-migration",
			Created: n.clock().Format(time.RFC3339),
			Entries: []ledger.Entry{
				{Account: ledger.NodeWalletPrefix + oldTok, Amount: -bal},
				{Account: ledger.NodeWalletPrefix + newTok, Amount: bal},
			},
		}); err != nil {
			return false, err
		}
	}
	delete(n.contactByBase, oldBase)
	c.PeerBase = newBase
	c.PeerHost = host(newBase)
	n.contactByBase[newBase] = c
	if v, ok := n.outSeq[oldBase]; ok {
		n.outSeq[newBase] = v
		delete(n.outSeq, oldBase)
	}
	if v, ok := n.inState[oldBase]; ok {
		n.inState[newBase] = v
		delete(n.inState, oldBase)
	}
	if v, ok := n.outbox[oldTok]; ok {
		n.outbox[newTok] = v
		delete(n.outbox, oldTok)
	}
	if v, ok := n.pushed[oldTok]; ok {
		n.pushed[newTok] = v
		delete(n.pushed, oldTok)
	}
	oldPrefix, newPrefix := oldBase+identityPath+"#", newBase+identityPath+"#"
	for kid, pub := range n.peerKeys {
		if strings.HasPrefix(kid, oldPrefix) {
			n.peerKeys[newPrefix+strings.TrimPrefix(kid, oldPrefix)] = pub
			delete(n.peerKeys, kid)
		}
	}
	return true, n.persistLocked()
}
