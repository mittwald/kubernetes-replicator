package common

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/cache"
)

// fakeController reports a fixed HasSynced result. When blocked is set,
// HasSynced waits on it, the way client-go's HasSynced waits on the queue
// lock while a replication pass holds it.
type fakeController struct {
	cache.Controller
	synced  bool
	blocked chan struct{}
	calls   int
}

func (c *fakeController) HasSynced() bool {
	c.calls++
	if c.blocked != nil {
		<-c.blocked
	}
	return c.synced
}

func withNamespaceController(t *testing.T, c cache.Controller) {
	t.Helper()
	prev := namespaceWatcher.NamespaceController
	namespaceWatcher.NamespaceController = c
	t.Cleanup(func() { namespaceWatcher.NamespaceController = prev })
}

func TestSyncedNotCachedBeforeInitialSync(t *testing.T) {
	withNamespaceController(t, &fakeController{synced: true})
	ctrl := &fakeController{synced: false}
	r := &GenericReplicator{Controller: ctrl}

	require.False(t, r.Synced())
	require.False(t, r.Synced())
	require.Equal(t, 2, ctrl.calls, "an unsynced result must be re-checked")

	ctrl.synced = true
	require.True(t, r.Synced())
}

func TestSyncedDoesNotWaitOnControllerAfterInitialSync(t *testing.T) {
	withNamespaceController(t, &fakeController{synced: true})
	ctrl := &fakeController{synced: true}
	r := &GenericReplicator{Controller: ctrl}

	require.True(t, r.Synced())

	// A replication pass now holds the queue lock: HasSynced would block.
	ctrl.blocked = make(chan struct{})
	defer close(ctrl.blocked)

	done := make(chan bool, 1)
	go func() { done <- r.Synced() }()

	select {
	case synced := <-done:
		require.True(t, synced)
	case <-time.After(time.Second):
		t.Fatal("Synced blocked on the controller after the initial sync")
	}
	require.Equal(t, 1, ctrl.calls)
}
