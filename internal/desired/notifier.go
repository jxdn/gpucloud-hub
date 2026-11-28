package desired

import "sync"

// Notifier wakes the desired-state long-polls of a cluster (spec 09 §9.2)
// when its desired revision changes. The hub creates one, passes Notify to
// the store (store.WithChangeNotifier), and gives it to the server; there is
// no package-level instance.
//
// Use it as: ch := n.Wait(id); read the revision; if there is nothing new,
// block on ch. Taking the channel before reading means a change committed
// in between is never missed.
type Notifier struct {
	mu    sync.Mutex
	chans map[string]chan struct{} // clusterID -> closed on the next Notify
}

// NewNotifier returns a Notifier with no waiters.
func NewNotifier() *Notifier {
	return &Notifier{chans: make(map[string]chan struct{})}
}

// Wait returns a channel that is closed by the next Notify for clusterID.
// Waiters that give up just stop reading it; nothing needs releasing.
func (n *Notifier) Wait(clusterID string) <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	ch, ok := n.chans[clusterID]
	if !ok {
		ch = make(chan struct{})
		n.chans[clusterID] = ch
	}
	return ch
}

// Notify wakes every current waiter of clusterID. The channel is dropped
// rather than replaced at once, so clusters nobody waits on (or deleted
// ones) don't keep an entry; the next Wait creates a fresh one.
func (n *Notifier) Notify(clusterID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ch, ok := n.chans[clusterID]; ok {
		close(ch)
		delete(n.chans, clusterID)
	}
}

// Waiting reports whether Wait was called for clusterID since its last
// Notify, that is whether a long-poll may be blocked on it. For tests and
// diagnostics.
func (n *Notifier) Waiting(clusterID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.chans[clusterID]
	return ok
}
