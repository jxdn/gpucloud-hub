package desired

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestNotifierWakesWaitersOfThatClusterOnly(t *testing.T) {
	n := NewNotifier()
	require.False(t, n.Waiting("c-a"))
	a1, a2, b := n.Wait("c-a"), n.Wait("c-a"), n.Wait("c-b")
	require.True(t, n.Waiting("c-a"))
	require.Equal(t, a1, a2, "waiters of one cluster share the channel")
	require.False(t, closed(a1))

	n.Notify("c-a")
	require.True(t, closed(a1))
	require.True(t, closed(a2))
	require.False(t, closed(b), "other clusters keep waiting")
	require.False(t, n.Waiting("c-a"))
	require.True(t, n.Waiting("c-b"))

	// The next Wait gets a fresh channel that the old Notify didn't close.
	a3 := n.Wait("c-a")
	require.False(t, closed(a3))
	n.Notify("c-a")
	require.True(t, closed(a3))
}

func TestNotifierWithoutWaitersKeepsNoState(t *testing.T) {
	n := NewNotifier()
	n.Notify("c-x") // nobody waits: no-op, no panic
	n.Notify("c-x")
	_ = n.Wait("c-y")
	n.Notify("c-y")
	n.mu.Lock()
	defer n.mu.Unlock()
	require.Empty(t, n.chans)
}

func TestNotifierConcurrent(t *testing.T) {
	n := NewNotifier()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			select {
			case <-n.Wait("c-a"):
			case <-time.After(50 * time.Millisecond): // Notify ran before Wait
			}
		}()
		go func() {
			defer wg.Done()
			n.Notify("c-a")
		}()
	}
	wg.Wait()
}
