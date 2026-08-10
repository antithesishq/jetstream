package world

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAddVisibleAccountForTest_AppendsToListReposRoster(t *testing.T) {
	t.Parallel()
	w := newRuntimeWorld(t, 4, 1)

	// A hidden account first, so the visible mapping is proven to route
	// roster positions through the appended index list rather than
	// assuming the extra index space is contiguous with visibility.
	hiddenIdx, hidden, err := w.AddHiddenAccountForTest(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, 4, hiddenIdx)
	require.Equal(t, 4, w.AccountCount(), "hidden account must not expand the roster")

	visIdx, vis, err := w.AddVisibleAccountForTest(context.Background(), 2)
	require.NoError(t, err)
	require.Equal(t, 5, visIdx, "visible account takes the next free extra index")
	require.Equal(t, 5, w.AccountCount(), "visible account expands the roster by one")

	// Full page: the visible DID is the last roster entry; the hidden
	// DID is absent.
	page, next, err := w.ListReposPage(0, 100)
	require.NoError(t, err)
	require.Len(t, page, 5)
	require.Equal(t, 5, next)
	require.Equal(t, vis.DID, page[4].DID)
	for _, entry := range page {
		require.NotEqual(t, hidden.DID, entry.DID, "hidden DID must stay omitted")
	}

	// Resume from the pre-append final cursor: exactly the discovery
	// shape — a page starting at the old roster end yields the new DID.
	tail, tailNext, err := w.ListReposPage(4, 100)
	require.NoError(t, err)
	require.Len(t, tail, 1)
	require.Equal(t, 5, tailNext)
	require.Equal(t, vis.DID, tail[0].DID)
	require.NotEmpty(t, tail[0].Rev, "visible account must advertise a real head")

	// Ground truth includes it (persisted repo), and it is servable.
	indices, err := w.AccountIndicesForTest()
	require.NoError(t, err)
	require.Contains(t, indices, visIdx)
	rp, _, err := w.LoadRepo(visIdx)
	require.NoError(t, err)
	require.Equal(t, vis.DID, rp.DID)
}

// The roster readers run on simulator HTTP paths while the appender runs
// from a workload goroutine; this pins the lock-free snapshot pattern
// under the race detector.
func TestAddVisibleAccountForTest_ConcurrentRosterReads(t *testing.T) {
	t.Parallel()
	w := newRuntimeWorld(t, 3, 1)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				n := w.AccountCount()
				page, next, err := w.ListReposPage(0, 1000)
				if err != nil {
					t.Error(err)
					return
				}
				// The page is a consistent prefix of some roster state:
				// its length can lag n (snapshot taken earlier) but next
				// must always equal the page length here (start=0).
				if next != len(page) {
					t.Errorf("next=%d len=%d", next, len(page))
					return
				}
				if len(page) < 3 || n < 3 {
					t.Errorf("roster shrank: n=%d len=%d", n, len(page))
					return
				}
			}
		}()
	}
	for range 3 {
		_, _, err := w.AddVisibleAccountForTest(context.Background(), 1)
		require.NoError(t, err)
	}
	close(stop)
	wg.Wait()
	require.Equal(t, 6, w.AccountCount())
}
