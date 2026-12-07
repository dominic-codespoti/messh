package node

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// toolAnnouncer remembers the tool list last announced to peers, so that
// rebuilds which change nothing do not make every peer refetch it.
type toolAnnouncer struct {
	mu   sync.Mutex
	last []byte
}

// changed records defs as announced and reports whether they differ from the
// previous ones.
func (a *toolAnnouncer) changed(defs any) bool {
	enc, err := json.Marshal(defs)
	if err != nil {
		return true // cannot tell: announce
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if bytes.Equal(a.last, enc) {
		return false
	}
	a.last = enc
	return true
}

// announceTools tells peers that were in contact recently that this device's
// tool list changed, so they refetch it now instead of at their next full
// refresh. It never contacts a peer that has been quiet or said it is going to
// sleep (a sleeping device with wake-on-pattern enabled could be woken by the
// traffic), and says nothing when the tools are the same as at the last
// announcement.
func (n *Node) announceTools() {
	if !n.announcer.changed(n.localDefs()) {
		return
	}
	for _, p := range n.roster.List() {
		if time.Since(n.peers.lastContact(p.ID)) > onlineWindow {
			continue
		}
		if asleep, _ := n.sleepState(p); asleep {
			continue
		}
		go n.pokePeer(p.ID)
	}
}

// pokePeer posts to the peer's /v1/tools-changed. Failure is fine: the peer
// still picks the change up at its next full refresh.
func (n *Node) pokePeer(id string) {
	ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
	defer cancel()
	tr := n.pinnedTransport(id)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	for _, addr := range n.peers.candidates(id) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+addr+"/v1/tools-changed", nil)
		if err != nil {
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		return
	}
}

// handleToolsChanged is the receiving side: refetch the caller's tool list,
// after any upkeep operation already in flight for it.
func (n *Node) handleToolsChanged(w http.ResponseWriter, r *http.Request) {
	n.peers.invalidate(r.Header.Get(hdrPeerID))
	w.WriteHeader(http.StatusNoContent)
}
